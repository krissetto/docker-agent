//go:build unix

package runtime

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/codingharness"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/subagent"
	"github.com/docker/docker-agent/pkg/team"
)

// acpHelperSentinel marks a re-exec of this test binary as the ACP agent used
// by the runtime integration tests below. It follows "--" so the testing
// package ignores it.
const acpHelperSentinel = "docker-agent-runtime-acp-helper-7c1f"

// TestACPHarnessHelper is not a test: when the test binary is launched with
// the sentinel it serves ACP on stdio and exits before the testing framework
// writes anything to stdout.
func TestACPHarnessHelper(t *testing.T) {
	idx := slices.Index(os.Args, acpHelperSentinel)
	if idx < 0 || idx+1 >= len(os.Args) {
		return
	}
	os.Exit(runACPHelper(os.Args[idx+1]))
}

// acpHelperLog appends one line to the shared state directory's log.
func acpHelperLog(dir, line string) {
	f, err := os.OpenFile(filepath.Join(dir, "log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = fmt.Fprintln(f, line)
}

func runACPHelper(dir string) int {
	cwd, _ := os.Getwd()
	acpHelperLog(dir, fmt.Sprintf("start pid=%d cwd=%s", os.Getpid(), cwd))
	ag := &acpHelperAgent{dir: dir, cancels: map[acp.SessionId]context.CancelFunc{}}
	conn := acp.NewAgentSideConnection(ag, os.Stdout, os.Stdin)
	ag.conn = conn
	<-conn.Done()
	acpHelperLog(dir, fmt.Sprintf("exit pid=%d", os.Getpid()))
	return 0
}

type acpHelperAgent struct {
	dir  string
	conn *acp.AgentSideConnection

	mu      sync.Mutex
	cancels map[acp.SessionId]context.CancelFunc
}

var (
	_ acp.Agent       = (*acpHelperAgent)(nil)
	_ acp.AgentLoader = (*acpHelperAgent)(nil)
)

func (a *acpHelperAgent) known(id acp.SessionId) bool {
	data, _ := os.ReadFile(filepath.Join(a.dir, "sessions"))
	return slices.Contains(strings.Fields(string(data)), string(id))
}

// turns counts completed prompts per conversation across helper processes.
func (a *acpHelperAgent) turns(id acp.SessionId, add bool) int {
	path := filepath.Join(a.dir, "turns-"+string(id))
	data, _ := os.ReadFile(path)
	n := len(data)
	if add {
		n++
		_ = os.WriteFile(path, []byte(strings.Repeat("x", n)), 0o600)
	}
	return n
}

func (*acpHelperAgent) Authenticate(context.Context, acp.AuthenticateRequest) (acp.AuthenticateResponse, error) {
	return acp.AuthenticateResponse{}, nil
}

func (*acpHelperAgent) Initialize(context.Context, acp.InitializeRequest) (acp.InitializeResponse, error) {
	return acp.InitializeResponse{ProtocolVersion: acp.ProtocolVersionNumber, AgentCapabilities: acp.AgentCapabilities{LoadSession: true}}, nil
}

func (*acpHelperAgent) Logout(context.Context, acp.LogoutRequest) (acp.LogoutResponse, error) {
	return acp.LogoutResponse{}, nil
}

func (a *acpHelperAgent) Cancel(_ context.Context, p acp.CancelNotification) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if cancel := a.cancels[p.SessionId]; cancel != nil {
		cancel()
	}
	return nil
}

func (*acpHelperAgent) CloseSession(context.Context, acp.CloseSessionRequest) (acp.CloseSessionResponse, error) {
	return acp.CloseSessionResponse{}, nil
}

func (*acpHelperAgent) ListSessions(context.Context, acp.ListSessionsRequest) (acp.ListSessionsResponse, error) {
	return acp.ListSessionsResponse{}, nil
}

func (a *acpHelperAgent) NewSession(_ context.Context, p acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	var b [6]byte
	_, _ = rand.Read(b[:])
	id := "acp-" + hex.EncodeToString(b[:])
	f, err := os.OpenFile(filepath.Join(a.dir, "sessions"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return acp.NewSessionResponse{}, err
	}
	_, _ = fmt.Fprintln(f, id)
	_ = f.Close()
	acpHelperLog(a.dir, fmt.Sprintf("new %s cwd=%s", id, p.Cwd))
	return acp.NewSessionResponse{SessionId: acp.SessionId(id)}, nil
}

func (a *acpHelperAgent) LoadSession(_ context.Context, p acp.LoadSessionRequest) (acp.LoadSessionResponse, error) {
	if !a.known(p.SessionId) {
		acpHelperLog(a.dir, fmt.Sprintf("load-miss %s", p.SessionId))
		return acp.LoadSessionResponse{}, errors.New("unknown session")
	}
	// Replayed history must not reach the runtime as a new turn.
	_ = a.conn.SessionUpdate(context.Background(), acp.SessionNotification{SessionId: p.SessionId, Update: acp.UpdateAgentMessageText("REPLAYED HISTORY")})
	acpHelperLog(a.dir, fmt.Sprintf("load %s cwd=%s", p.SessionId, p.Cwd))
	return acp.LoadSessionResponse{}, nil
}

func (*acpHelperAgent) ResumeSession(context.Context, acp.ResumeSessionRequest) (acp.ResumeSessionResponse, error) {
	return acp.ResumeSessionResponse{}, errors.New("unsupported")
}

func (*acpHelperAgent) SetSessionConfigOption(context.Context, acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	return acp.SetSessionConfigOptionResponse{}, nil
}

func (*acpHelperAgent) SetSessionMode(context.Context, acp.SetSessionModeRequest) (acp.SetSessionModeResponse, error) {
	return acp.SetSessionModeResponse{}, nil
}

func (a *acpHelperAgent) Prompt(ctx context.Context, p acp.PromptRequest) (acp.PromptResponse, error) {
	var text strings.Builder
	for _, block := range p.Prompt {
		if block.Text != nil {
			text.WriteString(block.Text.Text)
		}
	}
	prompt := text.String()
	acpHelperLog(a.dir, fmt.Sprintf("prompt %s %q", p.SessionId, prompt))
	ctx, cancel := context.WithCancel(ctx)
	a.mu.Lock()
	a.cancels[p.SessionId] = cancel
	a.mu.Unlock()
	defer cancel()
	update := func(u acp.SessionUpdate) {
		_ = a.conn.SessionUpdate(ctx, acp.SessionNotification{SessionId: p.SessionId, Update: u})
	}
	switch {
	case strings.Contains(prompt, "CRASH"):
		os.Exit(3)
	case strings.Contains(prompt, "ASK"):
		// Every child asks about the same tool call ID; option IDs are per process
		// so the selected outcome proves which decision reached which agent.
		tag := fmt.Sprint(os.Getpid())
		update(acp.StartToolCall("shared-call", "rm -rf build", acp.WithStartKind(acp.ToolKindExecute), acp.WithStartStatus(acp.ToolCallStatusPending), acp.WithStartRawInput(map[string]any{"cmd": "rm -rf build"})))
		resp, err := a.conn.RequestPermission(ctx, acp.RequestPermissionRequest{
			SessionId: p.SessionId,
			ToolCall:  acp.ToolCallUpdate{ToolCallId: "shared-call", Title: acp.Ptr("rm -rf build"), Kind: acp.Ptr(acp.ToolKindExecute), RawInput: map[string]any{"cmd": "rm -rf build"}},
			Options: []acp.PermissionOption{
				{Kind: acp.PermissionOptionKindAllowAlways, Name: "Always", OptionId: acp.PermissionOptionId("always-" + tag)},
				{Kind: acp.PermissionOptionKindAllowOnce, Name: "Allow", OptionId: acp.PermissionOptionId("allow-" + tag)},
				{Kind: acp.PermissionOptionKindRejectOnce, Name: "Reject", OptionId: acp.PermissionOptionId("reject-" + tag)},
			},
		})
		outcome := "cancelled"
		switch {
		case err != nil:
			outcome = "error"
		case resp.Outcome.Selected != nil:
			outcome = string(resp.Outcome.Selected.OptionId)
		}
		acpHelperLog(a.dir, fmt.Sprintf("decision %s %s", p.SessionId, outcome))
		status := acp.ToolCallStatusFailed
		if strings.HasPrefix(outcome, "allow-") {
			status = acp.ToolCallStatusCompleted
		}
		update(acp.UpdateToolCall("shared-call", acp.WithUpdateStatus(status)))
		update(acp.UpdateAgentMessageText("outcome " + strings.SplitN(outcome, "-", 2)[0]))
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	case strings.Contains(prompt, "LAUGH"):
		update(acp.UpdateAgentMessageText("ha"))
		update(acp.UpdateAgentMessageText("ha"))
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	case strings.Contains(prompt, "DANGLING"):
		update(acp.StartToolCall("call-d", "dangling", acp.WithStartKind(acp.ToolKindRead), acp.WithStartStatus(acp.ToolCallStatusInProgress)))
		update(acp.StartToolCall("call-q", "quiet", acp.WithStartKind(acp.ToolKindRead), acp.WithStartStatus(acp.ToolCallStatusInProgress)))
		update(acp.UpdateToolCall("call-q", acp.WithUpdateStatus(acp.ToolCallStatusCompleted)))
		update(acp.UpdateAgentMessageText("done"))
		return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
	case strings.Contains(prompt, "BLOCK"):
		update(acp.UpdateAgentMessageText("waiting"))
		<-ctx.Done()
		return acp.PromptResponse{StopReason: acp.StopReasonCancelled}, nil
	}
	update(acp.UpdatePlan(acp.PlanEntry{Content: "inspect", Status: acp.PlanEntryStatusCompleted, Priority: acp.PlanEntryPriorityHigh}, acp.PlanEntry{Content: "answer", Status: acp.PlanEntryStatusInProgress, Priority: acp.PlanEntryPriorityMedium}))
	update(acp.StartToolCall("call-1", "run tests", acp.WithStartKind(acp.ToolKindExecute), acp.WithStartStatus(acp.ToolCallStatusInProgress), acp.WithStartRawInput(map[string]any{"cmd": "go test"})))
	update(acp.UpdateToolCall("call-1", acp.WithUpdateStatus(acp.ToolCallStatusInProgress), acp.WithUpdateContent([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock("line1"))})))
	update(acp.UpdateToolCall("call-1", acp.WithUpdateStatus(acp.ToolCallStatusInProgress), acp.WithUpdateContent([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock("line1\nline2"))})))
	update(acp.UpdateToolCall("call-1", acp.WithUpdateStatus(acp.ToolCallStatusCompleted), acp.WithUpdateContent([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock("line1\nline2"))})))
	n := a.turns(p.SessionId, true)
	update(acp.SessionUpdate{UsageUpdate: &acp.SessionUsageUpdate{SessionUpdate: "usage_update", Used: 1000 * n, Size: 200000, Cost: &acp.Cost{Amount: 0.25 * float64(n), Currency: "USD"}}})
	lines := strings.Split(strings.TrimSpace(prompt), "\n")
	update(acp.UpdateAgentMessageText(fmt.Sprintf("turn %d: %s", n, lines[len(lines)-1])))
	return acp.PromptResponse{StopReason: acp.StopReasonEndTurn, Usage: &acp.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15}}, nil
}

// acpHarnessFixture is a runtime whose agents run the helper above over ACP.
type acpHarnessFixture struct {
	state string
	store *faultyStore
	// faulty runs the runtime on the fault-injecting wrapper; the wrapper hides
	// optional store capabilities (child creation), so only opt-in tests use it.
	faulty bool
}

func hasACPConversationAttribute(sess *session.Session) bool {
	for key := range sess.AttributesSnapshot() {
		if strings.Contains(key, ".acp/custom.") && !strings.HasSuffix(key, ".cost") {
			return true
		}
	}
	return false
}

// faultyStore fails, on demand, the session update recording an ACP
// conversation ID, simulating lost durability at exactly that write.
type faultyStore struct {
	session.Store
	failUpdates atomic.Bool
}

func (s *faultyStore) UpdateSession(ctx context.Context, sess *session.Session) error {
	if s.failUpdates.Load() && hasACPConversationAttribute(sess) {
		return errors.New("disk full")
	}
	return s.Store.UpdateSession(ctx, sess)
}

func newACPHarnessFixture(t *testing.T) *acpHarnessFixture {
	t.Helper()
	store, err := sqlitestore.New(t.Context(), filepath.Join(t.TempDir(), "sessions.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.(*session.SQLiteSessionStore).Close() })
	return &acpHarnessFixture{state: t.TempDir(), store: &faultyStore{Store: store}}
}

func (f *acpHarnessFixture) harness() *latest.HarnessConfig {
	return &latest.HarnessConfig{Type: "acp", Command: os.Args[0], Args: []string{"-test.run=^TestACPHarnessHelper$", "--", acpHelperSentinel, f.state}}
}

func (f *acpHarnessFixture) runtime(t *testing.T) *LocalRuntime {
	t.Helper()
	root := agent.New("root", "You are an external coder.", agent.WithHarness(f.harness()), agent.WithAsyncSubagents(latest.SubagentRef{Agent: "worker"}))
	worker := agent.New("worker", "You are a worker.", agent.WithHarness(f.harness()))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, worker)), WithSessionCompaction(false), WithModelStore(mockModelStore{}), WithSessionStore(f.runtimeStore()), WithHarnessFactory(codingharness.Factory))
	require.NoError(t, err)
	return rt
}

func (f *acpHarnessFixture) runtimeStore() session.Store {
	if f.faulty {
		return f.store
	}
	return f.store.Store
}

func (f *acpHarnessFixture) log(t *testing.T) []string {
	t.Helper()
	file, err := os.Open(filepath.Join(f.state, "log"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	defer file.Close()
	var lines []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	return lines
}

func (f *acpHarnessFixture) count(t *testing.T, prefix string) int {
	t.Helper()
	n := 0
	for _, line := range f.log(t) {
		if strings.HasPrefix(line, prefix) {
			n++
		}
	}
	return n
}

func (f *acpHarnessFixture) pids(t *testing.T) []int {
	t.Helper()
	var pids []int
	for _, line := range f.log(t) {
		var pid int
		if _, err := fmt.Sscanf(line, "start pid=%d", &pid); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

func requireProcessesExit(t *testing.T, pids []int) {
	t.Helper()
	require.Eventually(t, func() bool {
		// The driver reaps its own subprocess; a surviving PID (or zombie) is a leak.
		for _, pid := range pids {
			if syscall.Kill(pid, 0) == nil {
				return false
			}
		}
		return true
	}, 10*time.Second, 20*time.Millisecond)
}

// acpTurn submits content through the public handle and collects the turn's
// observed events until it stops, then awaits durable settlement.
func acpTurn(t *testing.T, ctx context.Context, h SessionHandle, content string) (string, []Event) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, acpTurnTimeout)
	defer cancel()
	obs, err := h.Observe(ctx, ObserveOptions{Buffer: 1024})
	require.NoError(t, err)
	defer obs.Cancel()
	sub, err := h.Submit(ctx, TurnInput{Content: content})
	require.NoError(t, err)
	var events []Event
collect:
	for {
		select {
		case env, ok := <-obs.Events:
			if !ok {
				break collect
			}
			if env.TurnID != sub.TurnID {
				continue
			}
			events = append(events, env.Event)
			if _, stopped := env.Event.(*StreamStoppedEvent); stopped {
				break collect
			}
		case <-ctx.Done():
			t.Errorf("turn %s did not stop: %v", sub.TurnID, ctx.Err())
			return sub.TurnID, events
		}
	}
	if err := h.AwaitTurn(ctx, sub.TurnID); ctx.Err() != nil {
		t.Errorf("turn %s did not settle: %v", sub.TurnID, err)
	}
	return sub.TurnID, events
}

// acpTurnTimeout bounds one observed turn, including settlement.
const acpTurnTimeout = 30 * time.Second

func firstAssistant(t *testing.T, h SessionHandle) string {
	t.Helper()
	snap, err := h.Snapshot(t.Context())
	require.NoError(t, err)
	for _, item := range snap.MessagesSnapshot() {
		if item.Message != nil && item.Message.Message.Role == chat.MessageRoleAssistant {
			return item.Message.Message.Content
		}
	}
	return ""
}

func lastAssistant(t *testing.T, h SessionHandle) string {
	t.Helper()
	snap, err := h.Snapshot(t.Context())
	require.NoError(t, err)
	return snap.GetLastAssistantMessageContent()
}

func eventsOf[T Event](events []Event) []T {
	var out []T
	for _, ev := range events {
		if typed, ok := ev.(T); ok {
			out = append(out, typed)
		}
	}
	return out
}

func requireNoACPErrors(t *testing.T, events []Event) {
	t.Helper()
	for _, e := range eventsOf[*ErrorEvent](events) {
		t.Fatalf("unexpected error event: %s", e.Error)
	}
}

func newACPRoot(t *testing.T, rt *LocalRuntime, dir string) SessionHandle {
	t.Helper()
	h, err := rt.CreateSession(t.Context(), session.New(session.WithWorkingDir(dir)), SessionBinding{AgentName: "root"})
	require.NoError(t, err)
	return h
}

func reopenACPRoot(t *testing.T, rt *LocalRuntime, store session.Store, id string) SessionHandle {
	t.Helper()
	loaded, err := store.GetSession(t.Context(), id)
	require.NoError(t, err)
	h, err := rt.CreateSession(t.Context(), loaded, SessionBinding{AgentName: "root"})
	require.NoError(t, err)
	return h
}

func (f *acpHarnessFixture) prompts(t *testing.T) []string {
	t.Helper()
	return slices.DeleteFunc(f.log(t), func(l string) bool { return !strings.HasPrefix(l, "prompt ") })
}

func acpExternalID(t *testing.T, store session.Store, id string) string {
	t.Helper()
	loaded, err := store.GetSession(t.Context(), id)
	require.NoError(t, err)
	for key, value := range loaded.AttributesSnapshot() {
		// Children may carry inherited attributes; only this session's own binding counts.
		if strings.HasPrefix(key, "docker-agent.harness.session."+id+".") && strings.Contains(key, ".acp/custom.") && !strings.HasSuffix(key, ".cost") {
			return value
		}
	}
	return ""
}

func TestACPHarnessLiveSessionStreamsAndProjectsTurns(t *testing.T) {
	f := newACPHarnessFixture(t)
	rt := f.runtime(t)
	defer rt.Close()
	dir := t.TempDir()
	h := newACPRoot(t, rt, dir)

	_, events := acpTurn(t, t.Context(), h, "first question")
	requireNoACPErrors(t, events)
	assert.Equal(t, "turn 1: first question", lastAssistant(t, h))

	plans := eventsOf[*HarnessPlanEvent](events)
	require.NotEmpty(t, plans)
	assert.Equal(t, []HarnessPlanEntry{{Content: "inspect", Status: "completed", Priority: "high"}, {Content: "answer", Status: "in_progress", Priority: "medium"}}, plans[len(plans)-1].Entries)

	var output strings.Builder
	for _, o := range eventsOf[*ToolCallOutputEvent](events) {
		output.WriteString(o.Output)
	}
	assert.Equal(t, "line1\nline2", output.String(), "cumulative tool output must render once")
	assert.NotEmpty(t, eventsOf[*ToolCallResponseEvent](events))

	usages := eventsOf[*TokenUsageEvent](events)
	require.NotEmpty(t, usages)
	last := usages[len(usages)-1].Usage
	assert.Equal(t, int64(200000), last.ContextLimit)
	assert.Equal(t, int64(1000), last.ContextLength, "owner projection keeps the harness context window")
	require.NotNil(t, last.LastMessage)
	assert.InDelta(t, 0.25, last.LastMessage.Cost, 1e-9)
	snap, err := h.Snapshot(t.Context())
	require.NoError(t, err)
	in, out := snap.Usage()
	assert.Equal(t, int64(1000), in+out, "durable counters carry the context window")

	_, events = acpTurn(t, t.Context(), h, "follow up only")
	requireNoACPErrors(t, events)
	assert.Equal(t, "turn 2: follow up only", lastAssistant(t, h))
	usages = eventsOf[*TokenUsageEvent](events)
	require.NotEmpty(t, usages)
	assert.InDelta(t, 0.25, usages[len(usages)-1].Usage.LastMessage.Cost, 1e-9, "cumulative session cost is charged per turn")
	assert.Equal(t, int64(2000), usages[len(usages)-1].Usage.ContextLength)

	assert.Equal(t, 1, f.count(t, "start "), "one live process across turns")
	assert.Equal(t, 1, f.count(t, "new "))
	assert.Contains(t, f.log(t), "start pid="+fmt.Sprint(f.pids(t)[0])+" cwd="+dir)
	prompts := f.prompts(t)
	require.Len(t, prompts, 2)
	assert.Contains(t, prompts[0], "first question")
	assert.NotContains(t, prompts[1], "first question")
	assert.Contains(t, prompts[1], "follow up only")
	assert.NotEmpty(t, acpExternalID(t, f.store, h.ID()))

	pids := f.pids(t)
	require.NoError(t, rt.Close())
	requireProcessesExit(t, pids)
}

func TestACPHarnessSQLiteColdResumeAfterRestart(t *testing.T) {
	f := newACPHarnessFixture(t)
	rt := f.runtime(t)
	dir := t.TempDir()
	h := newACPRoot(t, rt, dir)
	_, events := acpTurn(t, t.Context(), h, "first question")
	requireNoACPErrors(t, events)
	external := acpExternalID(t, f.store, h.ID())
	require.NotEmpty(t, external)
	require.NoError(t, rt.Close())
	requireProcessesExit(t, f.pids(t))

	rt = f.runtime(t)
	defer rt.Close()
	h = reopenACPRoot(t, rt, f.store, h.ID())
	_, events = acpTurn(t, t.Context(), h, "after restart")
	requireNoACPErrors(t, events)

	assert.Equal(t, "turn 2: after restart", lastAssistant(t, h))
	assert.Equal(t, 1, f.count(t, "new "), "restart must resume, not start over")
	assert.Contains(t, f.log(t), "load "+external+" cwd="+dir)
	for _, choice := range eventsOf[*AgentChoiceEvent](events) {
		assert.NotContains(t, choice.Content, "REPLAYED HISTORY", "load replay must not duplicate history")
	}
	prompts := f.prompts(t)
	require.Len(t, prompts, 2)
	assert.NotContains(t, prompts[1], "first question", "a resumed conversation only receives the new turn")
	usages := eventsOf[*TokenUsageEvent](events)
	require.NotEmpty(t, usages)
	assert.InDelta(t, 0.25, usages[len(usages)-1].Usage.LastMessage.Cost, 1e-9, "persisted baseline keeps per-turn cost after restart")
	assert.Equal(t, external, acpExternalID(t, f.store, h.ID()))
}

func TestACPHarnessColdRecoveryFailureIsVisible(t *testing.T) {
	f := newACPHarnessFixture(t)
	rt := f.runtime(t)
	h := newACPRoot(t, rt, t.TempDir())
	_, events := acpTurn(t, t.Context(), h, "first question")
	requireNoACPErrors(t, events)
	require.NoError(t, rt.Close())
	// The adapter forgot the conversation (e.g. its own state was wiped).
	require.NoError(t, os.Remove(filepath.Join(f.state, "sessions")))

	rt = f.runtime(t)
	defer rt.Close()
	h = reopenACPRoot(t, rt, f.store, h.ID())
	_, events = acpTurn(t, t.Context(), h, "after restart")

	errs := eventsOf[*ErrorEvent](events)
	require.NotEmpty(t, errs)
	assert.Contains(t, errs[0].Error, "cannot resume harness session")
	assert.Equal(t, 1, f.count(t, "new "), "a failed resume must not silently start a fresh conversation")
	assert.Equal(t, 1, f.count(t, "load-miss "))
	assert.Len(t, f.prompts(t), 1)
}

func TestACPHarnessCrashRecoversByResuming(t *testing.T) {
	f := newACPHarnessFixture(t)
	rt := f.runtime(t)
	defer rt.Close()
	h := newACPRoot(t, rt, t.TempDir())
	_, events := acpTurn(t, t.Context(), h, "please CRASH")
	require.NotEmpty(t, eventsOf[*ErrorEvent](events))
	external := acpExternalID(t, f.store, h.ID())
	require.NotEmpty(t, external, "an opened conversation is persisted before its prompt")

	_, events = acpTurn(t, t.Context(), h, "are you back")
	requireNoACPErrors(t, events)
	assert.Equal(t, "turn 1: are you back", lastAssistant(t, h))
	assert.Equal(t, 2, f.count(t, "start "))
	assert.Equal(t, 1, f.count(t, "new "))
	assert.Equal(t, 1, f.count(t, "load "+external))
}

func TestACPHarnessCancelKeepsLiveSession(t *testing.T) {
	f := newACPHarnessFixture(t)
	rt := f.runtime(t)
	defer rt.Close()
	h := newACPRoot(t, rt, t.TempDir())
	obs, err := h.Observe(t.Context(), ObserveOptions{Buffer: 1024})
	require.NoError(t, err)
	defer obs.Cancel()
	sub, err := h.Submit(t.Context(), TurnInput{Content: "BLOCK until canceled"})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return f.count(t, "prompt ") == 1 }, 10*time.Second, 10*time.Millisecond)
	_, err = h.Cancel(t.Context(), sub.TurnID)
	require.NoError(t, err)
	awaitCtx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	_ = h.AwaitTurn(awaitCtx, sub.TurnID)
	require.NoError(t, awaitCtx.Err(), "canceled ACP turn did not settle")

	_, events := acpTurn(t, t.Context(), h, "next")
	requireNoACPErrors(t, events)
	assert.Equal(t, "turn 1: next", lastAssistant(t, h))
	assert.Equal(t, 1, f.count(t, "start "), "cancel keeps the transport")
	assert.Equal(t, 1, f.count(t, "new "))
}

func TestACPHarnessStopClosesTransportAndRestartResumes(t *testing.T) {
	f := newACPHarnessFixture(t)
	rt := f.runtime(t)
	defer rt.Close()
	h := newACPRoot(t, rt, t.TempDir())
	_, events := acpTurn(t, t.Context(), h, "first question")
	requireNoACPErrors(t, events)
	pids := f.pids(t)
	require.Len(t, pids, 1)

	require.NoError(t, h.Release(t.Context()))
	requireProcessesExit(t, pids)

	h = reopenACPRoot(t, rt, f.store, h.ID())
	_, events = acpTurn(t, t.Context(), h, "restarted")
	requireNoACPErrors(t, events)
	assert.Equal(t, "turn 2: restarted", lastAssistant(t, h))
	assert.Equal(t, 1, f.count(t, "new "))
	assert.Equal(t, 2, f.count(t, "start "))
}

func TestACPHarnessParallelChildrenOwnTheirTransports(t *testing.T) {
	f := newACPHarnessFixture(t)
	rt := f.runtime(t)
	defer rt.Close()
	view := NewSessionRuntimeSupervisor(rt).Runtime()

	type node struct {
		h   SessionHandle
		dir string
	}
	runParallel := func(nodes []node, offset int) {
		var wg sync.WaitGroup
		results := make([][]Event, len(nodes))
		for i, n := range nodes {
			wg.Go(func() { _, results[i] = acpTurn(t, t.Context(), n.h, fmt.Sprintf("task %d", offset+i)) })
		}
		wg.Wait()
		for i := range nodes {
			requireNoACPErrors(t, results[i])
		}
	}

	// Two isolated roots in distinct workspaces run in parallel first; their
	// turns settle before any child exists, so child reports cannot extend them.
	var roots, children []node
	for range 2 {
		dir := t.TempDir()
		root, err := view.CreateSession(t.Context(), session.New(session.WithWorkingDir(dir)), SessionBinding{AgentName: "root"})
		require.NoError(t, err)
		roots = append(roots, node{root, dir})
	}
	runParallel(roots, 0)

	// Each root then gets two parallel children inheriting its working directory.
	for _, root := range roots {
		for range 2 {
			child, err := view.CreateSession(t.Context(), session.New(), SessionBinding{AgentName: "worker", ParentSessionID: root.h.ID()})
			require.NoError(t, err)
			children = append(children, node{child, root.dir})
		}
	}
	runParallel(children, len(roots))

	nodes := append(roots, children...)
	ids := map[string]bool{}
	log := strings.Join(f.log(t), "\n")
	for i, n := range nodes {
		// Child reports may wake their root later; the submitted turn's answer is the first.
		assert.Equal(t, fmt.Sprintf("turn 1: task %d", i), firstAssistant(t, n.h))
		id := acpExternalID(t, f.store, n.h.ID())
		require.NotEmpty(t, id)
		ids[id] = true
		assert.Contains(t, log, "new "+id+" cwd="+n.dir)
	}
	assert.Len(t, ids, len(nodes), "sessions never share a conversation")
	assert.GreaterOrEqual(t, f.count(t, "start "), len(nodes))
	assert.Equal(t, len(nodes), f.count(t, "new "))
}

func TestACPHarnessStreamsRepeatedChunksVerbatim(t *testing.T) {
	f := newACPHarnessFixture(t)
	rt := f.runtime(t)
	defer rt.Close()
	h := newACPRoot(t, rt, t.TempDir())
	_, events := acpTurn(t, t.Context(), h, "LAUGH please")
	requireNoACPErrors(t, events)
	assert.Equal(t, "haha", lastAssistant(t, h))
	var streamed strings.Builder
	for _, c := range eventsOf[*AgentChoiceEvent](events) {
		streamed.WriteString(c.Content)
	}
	assert.Equal(t, "haha", streamed.String())
}

func TestACPHarnessDoesNotInventToolOutcomes(t *testing.T) {
	f := newACPHarnessFixture(t)
	rt := f.runtime(t)
	defer rt.Close()
	h := newACPRoot(t, rt, t.TempDir())
	_, events := acpTurn(t, t.Context(), h, "DANGLING tools")
	requireNoACPErrors(t, events)
	responses := eventsOf[*ToolCallResponseEvent](events)
	require.Len(t, responses, 2)
	byName := map[string]*ToolCallResponseEvent{}
	for _, r := range responses {
		byName[r.ToolDefinition.Name] = r
	}
	require.Contains(t, byName, "quiet")
	require.Contains(t, byName, "dangling")
	assert.Empty(t, byName["quiet"].Response, "a reported completion without output stays empty")
	assert.NotContains(t, byName["dangling"].Response, "Completed by external harness")
	assert.Contains(t, byName["dangling"].Response, "did not report")
	assert.False(t, byName["dangling"].Result.IsError)
}

func TestACPHarnessAbortsPromptWhenIDCannotBeRecorded(t *testing.T) {
	f := newACPHarnessFixture(t)
	f.faulty = true
	rt := f.runtime(t)
	defer rt.Close()
	h := newACPRoot(t, rt, t.TempDir())
	f.store.failUpdates.Store(true)
	_, events := acpTurn(t, t.Context(), h, "first question")
	var recorded bool
	for _, e := range eventsOf[*ErrorEvent](events) {
		t.Log(e.Error)
		recorded = recorded || strings.Contains(e.Error, "cannot record harness session")
	}
	assert.True(t, recorded, "the turn fails visibly when the conversation ID cannot be stored")
	assert.Equal(t, 0, f.count(t, "prompt "), "an unrecorded conversation is never prompted")
	requireProcessesExit(t, f.pids(t))
	assert.Empty(t, acpExternalID(t, f.store, h.ID()))
}

func (f *acpHarnessFixture) decisions(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, line := range f.log(t) {
		if fields := strings.Fields(line); len(fields) == 3 && fields[0] == "decision" {
			out[fields[1]] = fields[2]
		}
	}
	return out
}

// TestACPHarnessChildApprovalsRouteThroughRootTree runs two real async children
// whose ACP agents concurrently ask about the same tool call ID. A human
// observing the root tree answers them oppositely; each agent must receive the
// single-use option matching its own decision.
func TestACPHarnessChildApprovalsRouteThroughRootTree(t *testing.T) {
	f := newACPHarnessFixture(t)
	rt := f.runtime(t)
	defer rt.Close()
	rootHandle := newACPRoot(t, rt, t.TempDir())
	view, err := rootHandle.Observe(t.Context(), ObserveOptions{Tree: true, OrderedTree: true, TreeInteractions: true, Buffer: 1024})
	require.NoError(t, err)
	defer view.Cancel()
	rootSession, err := rootHandle.Snapshot(t.Context())
	require.NoError(t, err)

	prompts := make(chan *ToolCallConfirmationEvent, 8)
	go func() {
		for u := range view.TreeUpdates {
			if u.Event != nil {
				if c, ok := u.Event.Event.(*ToolCallConfirmationEvent); ok {
					prompts <- c
				}
			}
		}
	}()

	var nodes [2]subagent.NodeID
	for i := range nodes {
		nodes[i], err = rt.subagents.Spawn(rootSession, "root", subagent.AllowedSubagent{Agent: "worker"}, fmt.Sprintf("ASK permission %d", i))
		require.NoError(t, err)
	}
	childIDs := map[string]int{}
	for i, id := range nodes {
		info, ok := rt.SubagentAttachInfo(id)
		require.True(t, ok)
		childIDs[info.Session.ID] = i
	}

	seen := map[string]*ToolCallConfirmationEvent{}
	timeout := time.After(20 * time.Second)
	for len(seen) < 2 {
		select {
		case c := <-prompts:
			_, isChild := childIDs[c.SessionID]
			require.True(t, isChild, "confirmation from unexpected session %s", c.SessionID)
			seen[c.SessionID] = c
		case <-timeout:
			t.Fatalf("expected two child confirmations via the root tree, got %d", len(seen))
		}
	}
	var requestIDs []string
	for _, c := range seen {
		requestIDs = append(requestIDs, c.RequestID)
	}
	require.NotEqual(t, requestIDs[0], requestIDs[1], "same ACP tool call ID never collapses two interactions")

	outcomes := map[string]string{}
	for childID, c := range seen {
		h, err := rt.SessionByID(childID)
		require.NoError(t, err)
		resume, want := ResumeApprove(), "allow"
		if childIDs[childID] == 1 {
			resume, want = ResumeReject("not that one"), "reject"
		}
		require.NoError(t, h.Respond(t.Context(), InteractionResponse{InteractionID: c.RequestID, Kind: InteractionConfirmation, Resume: resume}))
		outcomes[childID] = want
	}
	for _, id := range nodes {
		waitForAsyncChildIdle(t, rt, id)
	}

	decisions := f.decisions(t)
	require.Len(t, decisions, 2)
	for childID, want := range outcomes {
		external := acpExternalID(t, f.store, childID)
		require.NotEmpty(t, external)
		got := decisions[external]
		assert.True(t, strings.HasPrefix(got, want+"-"), "child %s: want %s option, got %q", childID, want, got)
		h, err := rt.SessionByID(childID)
		require.NoError(t, err)
		assert.Equal(t, "outcome "+want, firstAssistant(t, h))
	}
}

// TestACPHarnessHeadlessChildApprovalFailsClosed runs a real async child with
// no interactive view: its ACP agent is rejected without any prompt.
func TestACPHarnessHeadlessChildApprovalFailsClosed(t *testing.T) {
	f := newACPHarnessFixture(t)
	rt := f.runtime(t)
	defer rt.Close()
	rootHandle := newACPRoot(t, rt, t.TempDir())
	rootSession, err := rootHandle.Snapshot(t.Context())
	require.NoError(t, err)
	id, err := rt.subagents.Spawn(rootSession, "root", subagent.AllowedSubagent{Agent: "worker"}, "ASK headless")
	require.NoError(t, err)
	waitForAsyncChildIdle(t, rt, id)

	info, ok := rt.SubagentAttachInfo(id)
	require.True(t, ok)
	external := acpExternalID(t, f.store, info.Session.ID)
	require.NotEmpty(t, external)
	assert.True(t, strings.HasPrefix(f.decisions(t)[external], "reject-"), "headless child must be rejected, got %q", f.decisions(t)[external])
}
