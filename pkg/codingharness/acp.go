package codingharness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/harness"
)

const (
	acpClientName    = "docker-agent"
	acpClientVersion = "dev"

	acpCloseEOFGrace    = 2 * time.Second
	acpCloseTermGrace   = 2 * time.Second
	acpCloseSessTimeout = 2 * time.Second
	acpCancelTimeout    = 2 * time.Second
	acpHandshakeTimeout = 30 * time.Second
)

// acpTransport abstracts the stdio stream and lifecycle of an ACP agent peer
// so both real subprocesses and in-memory SDK pipe tests use the exact same
// client and session machinery.
type acpTransport interface {
	PeerInput() io.Writer
	PeerOutput() io.Reader
	Done() <-chan struct{}
	StderrDiagnostic() string
	Close(ctx context.Context) error
}

type acpTransportOpener func(ctx context.Context, spec acpCommandSpec, workingDir string) (acpTransport, error)

// acpProvider implements harness.Provider and harness.SessionOpener for ACP agents.
type acpProvider struct {
	spec acpCommandSpec
	open acpTransportOpener
}

var (
	_ harness.Provider      = (*acpProvider)(nil)
	_ harness.SessionOpener = (*acpProvider)(nil)
)

func newACPProvider(cfg *latest.HarnessConfig) (*acpProvider, error) {
	spec, err := resolveACPCommand(cfg)
	if err != nil {
		return nil, err
	}
	return &acpProvider{
		spec: spec,
		open: startACPSubprocess,
	}, nil
}

func (p *acpProvider) Name() string {
	return p.spec.Name
}

func (p *acpProvider) Run(_ context.Context, _ string, _ func(harness.Event)) error {
	return errors.New("acp harness requires a session host and working directory")
}

func (p *acpProvider) Resume(_ context.Context, _, _ string, _ func(harness.Event)) error {
	return errors.New("acp harness requires a session host and working directory")
}

func (p *acpProvider) Open(ctx context.Context, req harness.OpenRequest) (harness.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, acpHandshakeTimeout)
	defer cancel()
	cwd, err := validateWorkingDir(req.WorkingDir)
	if err != nil {
		return nil, err
	}

	transport, err := p.open(ctx, p.spec, cwd)
	if err != nil {
		return nil, err
	}

	client := &acpClient{}
	gate := &gatedReader{r: transport.PeerOutput(), ready: make(chan struct{})}
	conn := acp.NewClientSideConnection(client, transport.PeerInput(), gate)
	conn.SetLogger(slog.New(slog.DiscardHandler))
	close(gate.ready)

	sess := &acpSession{
		spec:      p.spec,
		transport: transport,
		conn:      conn,
		client:    client,
		done:      make(chan struct{}),
	}

	cleanupOnError := func(cause error) error {
		closeCtx, cancel := context.WithTimeout(context.Background(), acpCloseEOFGrace+acpCloseTermGrace)
		defer cancel()
		_ = sess.Close(closeCtx)
		return sess.decorateError(cause)
	}

	initResp, err := conn.Initialize(ctx, acp.InitializeRequest{
		ProtocolVersion: acp.ProtocolVersionNumber,
		ClientInfo: &acp.Implementation{
			Name:    acpClientName,
			Version: acpClientVersion,
		},
		// Explicitly advertise no client filesystem or terminal capabilities.
		ClientCapabilities: acp.ClientCapabilities{},
	})
	if err != nil {
		return nil, cleanupOnError(safeACPError("acp initialize", err))
	}
	if initResp.ProtocolVersion != acp.ProtocolVersionNumber {
		return nil, cleanupOnError(fmt.Errorf("unsupported acp protocol version %d (expected %d)", initResp.ProtocolVersion, acp.ProtocolVersionNumber))
	}
	sess.canCloseSession = initResp.AgentCapabilities.SessionCapabilities.Close != nil

	if req.ExternalID != "" {
		caps := initResp.AgentCapabilities
		switch {
		case caps.SessionCapabilities.Resume != nil:
			if _, err := conn.ResumeSession(ctx, acp.ResumeSessionRequest{
				SessionId:  acp.SessionId(req.ExternalID),
				Cwd:        cwd,
				McpServers: []acp.McpServer{},
			}); err != nil {
				return nil, cleanupOnError(safeACPError("acp resume session", err))
			}
			sess.id = req.ExternalID
		case caps.LoadSession:
			// client.activeTurn is nil during Open, so any historical SessionUpdate
			// notifications replayed during LoadSession are dropped.
			if _, err := conn.LoadSession(ctx, acp.LoadSessionRequest{
				SessionId:  acp.SessionId(req.ExternalID),
				Cwd:        cwd,
				McpServers: []acp.McpServer{},
			}); err != nil {
				return nil, cleanupOnError(safeACPError("acp load session", err))
			}
			sess.id = req.ExternalID
		default:
			return nil, cleanupOnError(fmt.Errorf("acp agent does not support resuming or loading session %q", req.ExternalID))
		}
	} else {
		newResp, err := conn.NewSession(ctx, acp.NewSessionRequest{
			Cwd:        cwd,
			McpServers: []acp.McpServer{},
		})
		if err != nil {
			return nil, cleanupOnError(safeACPError("acp new session", err))
		}
		if newResp.SessionId == "" {
			return nil, cleanupOnError(errors.New("acp new session returned empty session ID"))
		}
		sess.id = string(newResp.SessionId)
	}

	// Watch connection and transport lifecycle so Session.Done() closes on crash or teardown.
	go func() {
		select {
		case <-conn.Done():
		case <-transport.Done():
		case <-sess.done:
			return
		}
		sess.markDone()
	}()

	return sess, nil
}

func validateWorkingDir(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" || !filepath.IsAbs(dir) {
		return "", errors.New("acp session requires an absolute working directory")
	}
	return filepath.Clean(dir), nil
}

// safeACPError redacts peer-supplied JSON-RPC error messages and data down to
// operation + numeric code so secrets in peer errors cannot leak.
func safeACPError(op string, err error) error {
	if err == nil {
		return nil
	}
	var reqErr *acp.RequestError
	if errors.As(err, &reqErr) {
		if reqErr.Code == acp.NewAuthRequired(nil).Code {
			return fmt.Errorf("%s: authenticate the ACP adapter on the execution host and retry", op)
		}
		return fmt.Errorf("%s failed (rpc error code %d)", op, reqErr.Code)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s failed: %w", op, err)
	}
	return fmt.Errorf("%s failed: transport error", op)
}

type acpSession struct {
	spec            acpCommandSpec
	transport       acpTransport
	conn            *acp.ClientSideConnection
	client          *acpClient
	id              string
	canCloseSession bool

	turnMu    sync.Mutex
	doneOnce  sync.Once
	done      chan struct{}
	closeOnce sync.Once
	closeErr  error
}

func (s *acpSession) ID() string {
	return s.id
}

func (s *acpSession) Done() <-chan struct{} {
	return s.done
}

func (s *acpSession) markDone() {
	s.doneOnce.Do(func() {
		close(s.done)
	})
}

func (s *acpSession) Close(ctx context.Context) error {
	s.closeOnce.Do(func() {
		s.client.clearTurn()

		if s.canCloseSession && s.id != "" {
			select {
			case <-s.done:
			default:
				closeSessCtx, cancel := context.WithTimeout(ctx, acpCloseSessTimeout)
				closeDone := make(chan struct{})
				go func() {
					defer close(closeDone)
					_, _ = s.conn.CloseSession(closeSessCtx, acp.CloseSessionRequest{
						SessionId: acp.SessionId(s.id),
					})
				}()
				select {
				case <-closeDone:
				case <-closeSessCtx.Done():
				}
				cancel()
			}
		}

		s.closeErr = s.transport.Close(ctx)
		s.markDone()
	})
	return s.closeErr
}

func (s *acpSession) Prompt(ctx context.Context, prompt string, host harness.TurnHost) error {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()

	select {
	case <-s.done:
		return s.decorateError(errors.New("acp session is closed"))
	default:
	}

	turnCtx, cancelTurn := context.WithCancel(ctx)
	turn := newACPTurn(turnCtx, s.id, host)
	s.client.setTurn(turn)
	defer func() {
		turn.expire()
		s.client.clearTurnIf(turn)
		cancelTurn()
	}()

	// Use a detached context for the SDK Prompt RPC so the SDK does NOT emit a
	// second implicit session/cancel when ctx is cancelled; we send exactly one
	// explicit Cancel notification below.
	rpcCtx, cancelRPC := context.WithCancel(context.Background())
	defer cancelRPC()

	type promptOutcome struct {
		resp acp.PromptResponse
		err  error
	}
	outcomeCh := make(chan promptOutcome, 1)
	go func() {
		resp, err := s.conn.Prompt(rpcCtx, acp.PromptRequest{
			SessionId: acp.SessionId(s.id),
			Prompt:    []acp.ContentBlock{acp.TextBlock(prompt)},
		})
		outcomeCh <- promptOutcome{resp: resp, err: err}
	}()

	var outcome promptOutcome
	select {
	case outcome = <-outcomeCh:
	case <-ctx.Done():
		// Send one explicit session/cancel without blocking Prompt return if the
		// underlying transport write is wedged.
		go func() {
			cancelCtx, cancel := context.WithTimeout(context.Background(), acpCancelTimeout)
			defer cancel()
			_ = s.conn.Cancel(cancelCtx, acp.CancelNotification{
				SessionId: acp.SessionId(s.id),
			})
		}()

		timer := time.NewTimer(acpCancelTimeout)
		select {
		case outcome = <-outcomeCh:
			timer.Stop()
		case <-timer.C:
			// Agent ignored cancel or transport is stuck: tear down transport to
			// unblock stdio/SDK goroutines and bound hangs.
			cancelRPC()
			closeCtx, cancel := context.WithTimeout(context.Background(), acpCloseEOFGrace)
			_ = s.Close(closeCtx)
			cancel()
			return ctx.Err()
		}
	}

	if outcome.err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return s.decorateError(safeACPError("acp prompt", outcome.err))
	}

	turn.emit(harness.Event{
		Type:       harness.EventResult,
		Result:     turn.finalText(),
		SessionID:  s.id,
		Usage:      mapACPUsage(outcome.resp.Usage),
		StopReason: string(outcome.resp.StopReason),
	})

	if outcome.resp.StopReason == acp.StopReasonCancelled && ctx.Err() != nil {
		return ctx.Err()
	}

	return nil
}

func (s *acpSession) decorateError(err error) error {
	if err == nil {
		return nil
	}
	diag := s.transport.StderrDiagnostic()
	if diag == "" {
		return err
	}
	return fmt.Errorf("%w (%s)", err, diag)
}

// acpTurn holds the state for a single in-flight Prompt call.
type acpTurn struct {
	ctx       context.Context
	sessionID string
	host      harness.TurnHost

	eventMu    sync.Mutex
	expired    bool
	resultText strings.Builder
	toolCalls  map[acp.ToolCallId]*trackedToolCall
}

type trackedToolCall struct {
	kind string
	name string
	args string
}

func newACPTurn(ctx context.Context, sessionID string, host harness.TurnHost) *acpTurn {
	return &acpTurn{
		ctx:       ctx,
		sessionID: sessionID,
		host:      host,
		toolCalls: make(map[acp.ToolCallId]*trackedToolCall),
	}
}

func (t *acpTurn) expire() {
	t.eventMu.Lock()
	t.expired = true
	t.eventMu.Unlock()
}

func (t *acpTurn) emit(ev harness.Event) {
	t.eventMu.Lock()
	defer t.eventMu.Unlock()
	if t.expired || t.host.Event == nil {
		return
	}
	t.host.Event(ev)
}

func (t *acpTurn) finalText() string {
	t.eventMu.Lock()
	defer t.eventMu.Unlock()
	return t.resultText.String()
}

func (t *acpTurn) handleSessionUpdate(u acp.SessionUpdate) {
	t.eventMu.Lock()
	defer t.eventMu.Unlock()
	if t.expired {
		return
	}

	send := func(ev harness.Event) {
		if t.host.Event != nil {
			t.host.Event(ev)
		}
	}

	switch {
	case u.AgentMessageChunk != nil:
		if text := contentBlockText(u.AgentMessageChunk.Content); text != "" {
			t.resultText.WriteString(text)
			send(harness.Event{
				Type: harness.EventText,
				Text: text,
			})
		}

	case u.AgentThoughtChunk != nil:
		if text := contentBlockText(u.AgentThoughtChunk.Content); text != "" {
			send(harness.Event{
				Type:      harness.EventReasoning,
				Reasoning: text,
			})
		}

	case u.ToolCall != nil:
		tc := u.ToolCall
		args := marshalRawJSON(tc.RawInput)
		tracked := &trackedToolCall{
			kind: string(tc.Kind),
			name: tc.Title,
			args: args,
		}
		t.toolCalls[tc.ToolCallId] = tracked
		send(harness.Event{
			Type:     harness.EventToolCallStart,
			ToolID:   string(tc.ToolCallId),
			ToolName: tracked.name,
		})
		if tc.RawInput != nil {
			send(harness.Event{
				Type:     harness.EventToolCall,
				ToolID:   string(tc.ToolCallId),
				ToolName: tracked.name,
				ToolArgs: tracked.args,
			})
		}
		if tc.Status == acp.ToolCallStatusCompleted || tc.Status == acp.ToolCallStatusFailed {
			out := extractToolOutput(tc.RawOutput, tc.Content)
			send(harness.Event{
				Type:       harness.EventToolResult,
				ToolID:     string(tc.ToolCallId),
				ToolName:   tracked.name,
				ToolOutput: out,
				ToolError:  tc.Status == acp.ToolCallStatusFailed,
			})
		}

	case u.ToolCallUpdate != nil:
		upd := u.ToolCallUpdate
		tracked := t.toolCalls[upd.ToolCallId]
		if tracked == nil {
			tracked = &trackedToolCall{}
			t.toolCalls[upd.ToolCallId] = tracked
		}

		if upd.Kind != nil {
			tracked.kind = string(*upd.Kind)
		}
		callUpdated := false
		if upd.Title != nil && *upd.Title != "" && *upd.Title != tracked.name {
			tracked.name = *upd.Title
			callUpdated = true
		}
		if upd.RawInput != nil {
			tracked.args = marshalRawJSON(upd.RawInput)
			callUpdated = true
		}
		if callUpdated {
			send(harness.Event{
				Type:     harness.EventToolCall,
				ToolID:   string(upd.ToolCallId),
				ToolName: tracked.name,
				ToolArgs: tracked.args,
			})
		}

		isTerminal := upd.Status != nil && (*upd.Status == acp.ToolCallStatusCompleted || *upd.Status == acp.ToolCallStatusFailed)
		if !isTerminal && len(upd.Content) > 0 {
			if out := extractToolContent(upd.Content); out != "" {
				send(harness.Event{
					Type:       harness.EventToolOutput,
					ToolID:     string(upd.ToolCallId),
					ToolName:   tracked.name,
					ToolOutput: out,
				})
			}
		}

		if isTerminal {
			out := extractToolOutput(upd.RawOutput, upd.Content)
			send(harness.Event{
				Type:       harness.EventToolResult,
				ToolID:     string(upd.ToolCallId),
				ToolName:   tracked.name,
				ToolOutput: out,
				ToolError:  *upd.Status == acp.ToolCallStatusFailed,
			})
		}

	case u.Plan != nil:
		entries := make([]harness.PlanEntry, 0, len(u.Plan.Entries))
		for _, e := range u.Plan.Entries {
			entries = append(entries, harness.PlanEntry{
				Content:  e.Content,
				Status:   string(e.Status),
				Priority: string(e.Priority),
			})
		}
		send(harness.Event{
			Type: harness.EventPlan,
			Plan: entries,
		})

	case u.UsageUpdate != nil:
		ev := harness.Event{
			Type:        harness.EventContextUsage,
			ContextUsed: u.UsageUpdate.Used,
			ContextSize: u.UsageUpdate.Size,
		}
		if u.UsageUpdate.Cost != nil && (u.UsageUpdate.Cost.Currency == "" || strings.EqualFold(u.UsageUpdate.Cost.Currency, "USD")) {
			cost := u.UsageUpdate.Cost.Amount
			ev.SessionCost = &cost
		}
		send(ev)
	}
}

// acpClient implements acp.Client. It deliberately refuses all client FS and
// terminal RPCs and routes session updates & permission requests to the active turn.
type acpClient struct {
	mu         sync.RWMutex
	activeTurn *acpTurn
}

var _ acp.Client = (*acpClient)(nil)

func (c *acpClient) setTurn(turn *acpTurn) {
	c.mu.Lock()
	c.activeTurn = turn
	c.mu.Unlock()
}

func (c *acpClient) clearTurn() {
	c.mu.Lock()
	c.activeTurn = nil
	c.mu.Unlock()
}

func (c *acpClient) clearTurnIf(turn *acpTurn) {
	c.mu.Lock()
	if c.activeTurn == turn {
		c.activeTurn = nil
	}
	c.mu.Unlock()
}

func (c *acpClient) currentTurn() *acpTurn {
	c.mu.RLock()
	turn := c.activeTurn
	c.mu.RUnlock()
	return turn
}

func (c *acpClient) SessionUpdate(_ context.Context, params acp.SessionNotification) error {
	turn := c.currentTurn()
	if turn == nil || string(params.SessionId) != turn.sessionID {
		return nil
	}
	turn.handleSessionUpdate(params.Update)
	return nil
}

func (c *acpClient) RequestPermission(ctx context.Context, params acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	turn := c.currentTurn()
	if turn == nil || string(params.SessionId) != turn.sessionID || turn.ctx.Err() != nil || ctx.Err() != nil {
		return acp.RequestPermissionResponse{
			Outcome: acp.NewRequestPermissionOutcomeCancelled(),
		}, nil
	}

	if turn.host.RequestPermission == nil {
		return acp.RequestPermissionResponse{
			Outcome: mapPermissionDecision(harness.RejectOnce, params.Options),
		}, nil
	}

	// Bind permission request lifetime to both the RPC context and the active turn context.
	permCtx, cancel := context.WithCancel(turn.ctx)
	defer cancel()
	go func() {
		select {
		case <-ctx.Done():
			cancel()
		case <-permCtx.Done():
		}
	}()

	// Permission requests may carry only a toolCallId and a patch to its last
	// reported state. Never substitute another call's details.
	turn.eventMu.Lock()
	req := harness.PermissionRequest{ToolID: string(params.ToolCall.ToolCallId)}
	if known := turn.toolCalls[params.ToolCall.ToolCallId]; known != nil {
		req.Title, req.Kind, req.Arguments = known.name, known.kind, known.args
	}
	turn.eventMu.Unlock()
	if params.ToolCall.RawInput != nil {
		req.Arguments = marshalRawJSON(params.ToolCall.RawInput)
	}
	if params.ToolCall.Title != nil {
		req.Title = *params.ToolCall.Title
	}
	if params.ToolCall.Kind != nil {
		req.Kind = string(*params.ToolCall.Kind)
	}

	decision, err := turn.host.RequestPermission(permCtx, req)
	if err != nil || permCtx.Err() != nil {
		return acp.RequestPermissionResponse{
			Outcome: acp.NewRequestPermissionOutcomeCancelled(),
		}, nil
	}

	return acp.RequestPermissionResponse{
		Outcome: mapPermissionDecision(decision, params.Options),
	}, nil
}

// mapPermissionDecision maps a harness.PermissionDecision onto the options
// offered by the ACP agent by PermissionOptionKind. It never upgrades a
// single-use decision into a permanent grant (allow_always).
func mapPermissionDecision(decision harness.PermissionDecision, options []acp.PermissionOption) acp.RequestPermissionOutcome {
	var wantKind acp.PermissionOptionKind
	switch decision {
	case harness.AllowOnce:
		wantKind = acp.PermissionOptionKindAllowOnce
	case harness.RejectOnce:
		wantKind = acp.PermissionOptionKindRejectOnce
	case harness.Cancelled:
		return acp.NewRequestPermissionOutcomeCancelled()
	default:
		return acp.NewRequestPermissionOutcomeCancelled()
	}

	seen := make(map[acp.PermissionOptionId]bool, len(options))
	var id acp.PermissionOptionId
	for _, opt := range options {
		if opt.OptionId == "" || seen[opt.OptionId] {
			return acp.NewRequestPermissionOutcomeCancelled()
		}
		seen[opt.OptionId] = true
		if id == "" && opt.Kind == wantKind {
			id = opt.OptionId
		}
	}
	if id != "" {
		return acp.NewRequestPermissionOutcomeSelected(id)
	}
	return acp.NewRequestPermissionOutcomeCancelled()
}

func (c *acpClient) ReadTextFile(_ context.Context, _ acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	return acp.ReadTextFileResponse{}, acp.NewMethodNotFound("fs/read_text_file")
}

func (c *acpClient) WriteTextFile(_ context.Context, _ acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	return acp.WriteTextFileResponse{}, acp.NewMethodNotFound("fs/write_text_file")
}

func (c *acpClient) CreateTerminal(_ context.Context, _ acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	return acp.CreateTerminalResponse{}, acp.NewMethodNotFound("terminal/create")
}

func (c *acpClient) KillTerminal(_ context.Context, _ acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	return acp.KillTerminalResponse{}, acp.NewMethodNotFound("terminal/kill")
}

func (c *acpClient) TerminalOutput(_ context.Context, _ acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	return acp.TerminalOutputResponse{}, acp.NewMethodNotFound("terminal/output")
}

func (c *acpClient) ReleaseTerminal(_ context.Context, _ acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	return acp.ReleaseTerminalResponse{}, acp.NewMethodNotFound("terminal/release")
}

func (c *acpClient) WaitForTerminalExit(_ context.Context, _ acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	return acp.WaitForTerminalExitResponse{}, acp.NewMethodNotFound("terminal/wait_for_exit")
}

func mapACPUsage(u *acp.Usage) *harness.Usage {
	if u == nil {
		return nil
	}
	out := &harness.Usage{
		InputTokens:  u.InputTokens,
		OutputTokens: u.OutputTokens,
	}
	if u.CachedReadTokens != nil {
		out.CacheReadInputTokens = *u.CachedReadTokens
	}
	if u.CachedWriteTokens != nil {
		out.CacheCreationInputTokens = *u.CachedWriteTokens
	}
	return out
}

func contentBlockText(block acp.ContentBlock) string {
	if block.Text != nil {
		return block.Text.Text
	}
	return ""
}

func marshalRawJSON(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

func extractToolOutput(rawOutput any, content []acp.ToolCallContent) string {
	if out := extractToolContent(content); out != "" {
		return out
	}
	return marshalRawJSON(rawOutput)
}

func extractToolContent(content []acp.ToolCallContent) string {
	if len(content) == 0 {
		return ""
	}
	var parts []string
	for _, c := range content {
		switch {
		case c.Content != nil:
			if text := contentBlockText(c.Content.Content); text != "" {
				parts = append(parts, text)
			}
		case c.Diff != nil:
			parts = append(parts, fmt.Sprintf("diff %s:\n%s", c.Diff.Path, c.Diff.NewText))
		}
	}
	return strings.Join(parts, "\n")
}

// subprocessTransport runs an ACP agent as a child subprocess in its own
// process group / job object with bounded stderr capture and clean teardown.
type subprocessTransport struct {
	cmd    *exec.Cmd
	tree   *processTree
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr *boundedStderr

	waitDone  chan struct{}
	closeOnce sync.Once
}

func startACPSubprocess(_ context.Context, spec acpCommandSpec, workingDir string) (acpTransport, error) {
	cmd := exec.Command(spec.Command, spec.Args...)
	cmd.Dir = workingDir
	cmd.WaitDelay = acpCloseEOFGrace
	configureProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("acp stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("acp stdout pipe: %w", err)
	}

	stderr := newBoundedStderr(defaultMaxStderrBytes)
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			if spec.Name != "acp/custom" {
				return nil, fmt.Errorf("%s: install %s on the execution host or configure a custom harness.command: %w", spec.Name, spec.Command, fs.ErrNotExist)
			}
			return nil, fmt.Errorf("ACP executable not found; install the adapter or check harness.command on the execution host: %w", fs.ErrNotExist)
		}
		return nil, errors.New("ACP subprocess could not start; check executable permissions and the session working directory")
	}

	tree, err := attachProcessTree(cmd)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("attach acp subprocess tree: %w", err)
	}

	t := &subprocessTransport{
		cmd:      cmd,
		tree:     tree,
		stdin:    stdin,
		stdout:   stdout,
		stderr:   stderr,
		waitDone: make(chan struct{}),
	}

	go func() {
		_ = cmd.Wait()
		t.tree.finishAndClear()
		close(t.waitDone)
	}()

	return t, nil
}

func (t *subprocessTransport) PeerInput() io.Writer  { return t.stdin }
func (t *subprocessTransport) PeerOutput() io.Reader { return t.stdout }
func (t *subprocessTransport) Done() <-chan struct{} { return t.waitDone }
func (t *subprocessTransport) StderrDiagnostic() string {
	return t.stderr.Diagnostic()
}

func (t *subprocessTransport) Close(ctx context.Context) error {
	t.closeOnce.Do(func() {
		// 1. Signal EOF on stdin so well-behaved agents exit cleanly.
		_ = t.stdin.Close()

		waitGrace := func(d time.Duration) bool {
			timer := time.NewTimer(d)
			defer timer.Stop()
			select {
			case <-t.waitDone:
				return true
			case <-timer.C:
				return false
			case <-ctx.Done():
				return false
			}
		}

		// 2. Escalate to SIGTERM then SIGKILL on the whole process tree if still running.
		if !waitGrace(acpCloseEOFGrace) {
			t.tree.terminate()
			if !waitGrace(acpCloseTermGrace) {
				t.tree.kill()
				<-t.waitDone
			}
		}

		_ = t.stdout.Close()
	})
	return nil
}

// gatedReader blocks Read until ready is closed, guaranteeing SetLogger runs
// before acp.ClientSideConnection consumes any bytes from peer output.
type gatedReader struct {
	r     io.Reader
	ready chan struct{}
}

func (g *gatedReader) Read(p []byte) (int, error) {
	<-g.ready
	return g.r.Read(p)
}
