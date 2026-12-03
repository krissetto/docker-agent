package runtime

import (
	"context"
	"hash/fnv"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/memory"
	"github.com/docker/docker-agent/pkg/memory/database/sqlite"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/model/provider/contracts"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/chathistory"
	"github.com/docker/docker-agent/pkg/tools/builtin/recallmemory"
)

type recordedModelCall struct {
	messages []chat.Message
	tools    []tools.Tool
}

type recallLifecycleProvider struct {
	id      modelsdev.ID
	mu      sync.Mutex
	streams []chat.MessageStream
	calls   []recordedModelCall
}

func (p *recallLifecycleProvider) ID() modelsdev.ID { return p.id }

func (p *recallLifecycleProvider) BaseConfig() base.Config {
	return base.Config{
		RebuildProvider: func(context.Context, *latest.ModelConfig, ...options.Opt) (contracts.Provider, error) {
			return p, nil
		},
	}
}

func (p *recallLifecycleProvider) enqueue(streams ...chat.MessageStream) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.streams = append(p.streams, streams...)
}

func (p *recallLifecycleProvider) CreateChatCompletionStream(
	_ context.Context,
	messages []chat.Message,
	reqTools []tools.Tool,
) (chat.MessageStream, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	msgsCopy := make([]chat.Message, len(messages))
	copy(msgsCopy, messages)
	toolsCopy := make([]tools.Tool, len(reqTools))
	copy(toolsCopy, reqTools)
	p.calls = append(p.calls, recordedModelCall{
		messages: msgsCopy,
		tools:    toolsCopy,
	})

	if len(p.streams) == 0 {
		return newStreamBuilder().AddContent("unexpected default").AddStopWithUsage(1, 1).Build(), nil
	}
	next := p.streams[0]
	p.streams = p.streams[1:]
	return next, nil
}

func (p *recallLifecycleProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

func (p *recallLifecycleProvider) callAt(idx int) recordedModelCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[idx]
}

type blockingExtractionProvider struct {
	id          modelsdev.ID
	startedOnce sync.Once
	started     chan struct{}
	release     chan struct{}
	firstDone   atomic.Bool
	inFlight    atomic.Int32
	calls       atomic.Int32
}

func newBlockingExtractionProvider() *blockingExtractionProvider {
	return &blockingExtractionProvider{
		id:      modelsdev.NewID("test", "fake-extractor"),
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (p *blockingExtractionProvider) ID() modelsdev.ID { return p.id }

func (p *blockingExtractionProvider) BaseConfig() base.Config { return base.Config{} }

func (p *blockingExtractionProvider) CreateChatCompletionStream(
	ctx context.Context,
	_ []chat.Message,
	_ []tools.Tool,
) (chat.MessageStream, error) {
	p.inFlight.Add(1)
	defer p.inFlight.Add(-1)

	callNum := p.calls.Add(1)
	if callNum == 1 {
		p.startedOnce.Do(func() { close(p.started) })
		select {
		case <-p.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		p.firstDone.Store(true)
		payload := `{"facts":[{"key":"user_editor","text":"User prefers Neovim.","category":"preference","tier":"context"},{"key":"past_choice","text":"Project chose Redis.","category":"decision","tier":"long_term"}]}`
		return newStreamBuilder().AddContent(payload).AddStopWithUsage(12, 24).Build(), nil
	}

	return newStreamBuilder().AddContent(`{"facts":[]}`).AddStopWithUsage(4, 2).Build(), nil
}

type deterministicEmbeddingProvider struct {
	id modelsdev.ID
}

func (p *deterministicEmbeddingProvider) ID() modelsdev.ID { return p.id }

func (p *deterministicEmbeddingProvider) BaseConfig() base.Config { return base.Config{} }

func (p *deterministicEmbeddingProvider) CreateChatCompletionStream(
	_ context.Context,
	_ []chat.Message,
	_ []tools.Tool,
) (chat.MessageStream, error) {
	return newStreamBuilder().AddStopWithUsage(1, 0).Build(), nil
}

func (p *deterministicEmbeddingProvider) CreateEmbedding(
	_ context.Context,
	text string,
) (*contracts.EmbeddingResult, error) {
	const dims = 8
	vec := make([]float64, dims)
	for tok := range strings.FieldsSeq(strings.ToLower(text)) {
		h := fnv.New32a()
		_, _ = h.Write([]byte(tok))
		vec[int(h.Sum32())%dims] += 1.0
	}
	return &contracts.EmbeddingResult{
		Embedding:   vec,
		InputTokens: int64(len(strings.Fields(text))),
		TotalTokens: int64(len(strings.Fields(text))),
	}, nil
}

func recallSystemPrefix(messages []chat.Message) string {
	var parts []string
	for _, m := range messages {
		if m.Role == chat.MessageRoleSystem {
			parts = append(parts, m.Content)
		}
	}
	return strings.Join(parts, "\n---\n")
}

func recallToolResultContent(messages []chat.Message, toolCallID string) string {
	for _, m := range messages {
		if m.Role == chat.MessageRoleTool && m.ToolCallID == toolCallID {
			return m.Content
		}
	}
	return ""
}

func recallSubmitAndAwait(t *testing.T, h *sessionHandle, reqID, content string) {
	t.Helper()
	submission, err := h.Submit(t.Context(), TurnInput{Content: content, RequestID: reqID})
	require.NoError(t, err)
	require.NoError(t, h.AwaitTurn(t.Context(), submission.TurnID))
}

func TestRecallLifecycleIntegration(t *testing.T) {
	ctx := t.Context()

	workspace := t.TempDir()
	recallDBPath := filepath.Join(t.TempDir(), "recall.db")
	recallStore, err := sqlite.NewRecallStore(recallDBPath)
	require.NoError(t, err)
	var storeClosed atomic.Bool
	t.Cleanup(func() {
		if storeClosed.CompareAndSwap(false, true) {
			_ = recallStore.Close()
		}
	})

	sessionStore := session.NewInMemorySessionStore()
	mainProv := &recallLifecycleProvider{id: modelsdev.NewID("test", "main-model")}
	extractProv := newBlockingExtractionProvider()
	embedProv := &deterministicEmbeddingProvider{id: modelsdev.NewID("test", "fake-embedder")}

	const namespace = "test-recall-ns"

	root := agent.New("root", "You are a helpful assistant.",
		agent.WithModel(mainProv),
		agent.WithToolSets(chathistory.New(true), recallmemory.New()),
		agent.WithRecall(&agent.Recall{
			Store:            recallStore,
			ExtractionModel:  extractProv,
			EmbeddingModel:   embedProv,
			Namespace:        namespace,
			IndexChatHistory: true,
			CrossThread:      true,
			ChatHistoryTool:  true,
			MemoryRecallTool: true,
		}),
	)

	rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root)),
		WithSessionStore(sessionStore),
		WithSessionCompaction(false),
		WithModelStore(mockModelStoreWithLimit{limit: 100_000}),
		WithWorkingDir(workspace),
	)
	require.NoError(t, err)
	var rtClosed atomic.Bool
	t.Cleanup(func() {
		if rtClosed.CompareAndSwap(false, true) {
			_ = rt.Close()
		}
	})

	// Phase 1: Session 1 turns 1 & 2 complete while fake extractor is blocked.
	sess1 := session.New(session.WithWorkingDir(workspace))
	handle1, err := rt.CreateSession(ctx, sess1, SessionBinding{AgentName: "root"})
	require.NoError(t, err)
	h1 := handle1.(*sessionHandle)

	mainProv.enqueue(
		newStreamBuilder().AddContent("Noted your preferences.").AddStopWithUsage(20, 10).Build(),
		newStreamBuilder().AddContent("Second turn complete.").AddStopWithUsage(25, 10).Build(),
	)

	recallSubmitAndAwait(t, h1, "s1-t1", "I prefer Neovim and our project chose Redis for caching. Marker: ALPHA_PRECOMPACT_99.")

	select {
	case <-extractProv.started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for background extractor to start")
	}

	recallSubmitAndAwait(t, h1, "s1-t2", "Second turn while extractor is still blocked.")
	require.False(t, extractProv.firstDone.Load(), "turn 2 must complete while extractor is still blocked")

	require.GreaterOrEqual(t, mainProv.callCount(), 2)
	turn1Prefix := recallSystemPrefix(mainProv.callAt(0).messages)
	turn2Prefix := recallSystemPrefix(mainProv.callAt(1).messages)
	assert.Equal(t, turn1Prefix, turn2Prefix, "pinned prefix must stay stable across turns 1 and 2")
	assert.NotContains(t, turn1Prefix, "User prefers Neovim.")

	// Phase 2: Release fake extractor, wait deterministically for curated facts,
	// search curated long_term through recall_memory immediately, and verify
	// pinned prefix remains equal mid-session.
	close(extractProv.release)

	persisted1, err := sessionStore.GetSession(ctx, h1.ID())
	require.NoError(t, err)
	scope := recallFactScope(persisted1, root)
	require.NotEmpty(t, scope)

	require.Eventually(t, func() bool {
		facts, listErr := recallStore.ListFacts(ctx, scope, memory.ListFactsOptions{})
		if listErr != nil {
			return false
		}
		var hasContext, hasLongTerm bool
		for _, f := range facts {
			if f.Key == "user_editor" && f.Tier == memory.TierContext {
				hasContext = true
			}
			if f.Key == "past_choice" && f.Tier == memory.TierLongTerm {
				hasLongTerm = true
			}
		}
		return hasContext && hasLongTerm
	}, 5*time.Second, 20*time.Millisecond, "curated context and long_term facts should be indexed after releasing extractor")

	turn3StartIdx := mainProv.callCount()
	mainProv.enqueue(
		newStreamBuilder().
			AddToolCallName("call_recall_1", "recall_memory").
			AddToolCallArguments("call_recall_1", `{"query":"Redis","tier":"long_term","limit":5}`).
			AddToolCallStopWithUsage(30, 15).
			Build(),
		newStreamBuilder().
			AddContent("Our project chose Redis.").
			AddStopWithUsage(40, 10).
			Build(),
	)

	recallSubmitAndAwait(t, h1, "s1-t3", "What did we choose for caching?")

	require.GreaterOrEqual(t, mainProv.callCount(), turn3StartIdx+2)
	turn3FirstCall := mainProv.callAt(turn3StartIdx)
	turn3SecondCall := mainProv.callAt(turn3StartIdx + 1)

	assert.Equal(t, turn1Prefix, recallSystemPrefix(turn3FirstCall.messages),
		"pinned prefix must remain unchanged mid-session before compaction")
	recallResult := recallToolResultContent(turn3SecondCall.messages, "call_recall_1")
	assert.Contains(t, recallResult, "Project chose Redis.",
		"recall_memory must immediately find curated long_term fact")

	// Phase 3: Successful compaction refreshes pinned prefix and pre-compaction
	// chat history remains searchable via search_chat_history.
	mainProv.enqueue(
		newStreamBuilder().
			AddContent("Summary: user shared editor preference and Redis decision.").
			AddStopWithUsage(50, 20).
			Build(),
	)

	compactEvents := make(chan Event, 256)
	require.NoError(t, h1.Compact(ctx, "", NewChannelSink(compactEvents)))
	var sawStarted bool
	var completedOutcome string
	compactDeadline := time.After(5 * time.Second)
	for completedOutcome == "" {
		select {
		case ev := <-compactEvents:
			if e, ok := ev.(*SessionCompactionEvent); ok {
				switch e.Status {
				case "started":
					sawStarted = true
				case "completed":
					completedOutcome = e.Outcome
					if completedOutcome == "" {
						completedOutcome = "completed"
					}
				}
			}
		case <-compactDeadline:
			t.Fatal("timed out waiting for compaction completed event")
		}
	}
	assert.True(t, sawStarted, "compaction must emit started event")
	assert.Equal(t, "applied", completedOutcome, "compaction must complete with applied outcome")

	turn4StartIdx := mainProv.callCount()
	mainProv.enqueue(
		newStreamBuilder().
			AddToolCallName("call_history_1", "search_chat_history").
			AddToolCallArguments("call_history_1", `{"query":"ALPHA_PRECOMPACT_99","scope":"current","limit":5}`).
			AddToolCallStopWithUsage(30, 15).
			Build(),
		newStreamBuilder().
			AddContent("Found the pre-compaction message.").
			AddStopWithUsage(40, 10).
			Build(),
	)

	recallSubmitAndAwait(t, h1, "s1-t4", "Find ALPHA_PRECOMPACT_99 in our earlier chat.")

	require.GreaterOrEqual(t, mainProv.callCount(), turn4StartIdx+2)
	turn4FirstCall := mainProv.callAt(turn4StartIdx)
	turn4SecondCall := mainProv.callAt(turn4StartIdx + 1)

	turn4Prefix := recallSystemPrefix(turn4FirstCall.messages)
	assert.Contains(t, turn4Prefix, "User prefers Neovim.",
		"successful compaction must refresh the pinned prefix with curated context facts")
	historyResult := recallToolResultContent(turn4SecondCall.messages, "call_history_1")
	assert.Contains(t, historyResult, "ALPHA_PRECOMPACT_99",
		"pre-compaction chat must remain searchable via search_chat_history")

	// Phase 4: New session in the same workspace sees curated context immediately.
	sess2 := session.New(session.WithWorkingDir(workspace))
	handle2, err := rt.CreateSession(ctx, sess2, SessionBinding{AgentName: "root"})
	require.NoError(t, err)
	h2 := handle2.(*sessionHandle)

	sess2StartIdx := mainProv.callCount()
	mainProv.enqueue(
		newStreamBuilder().AddContent("Hello in session 2!").AddStopWithUsage(15, 5).Build(),
	)

	recallSubmitAndAwait(t, h2, "s2-t1", "Hello new session.")

	require.GreaterOrEqual(t, mainProv.callCount(), sess2StartIdx+1)
	sess2Prefix := recallSystemPrefix(mainProv.callAt(sess2StartIdx).messages)
	assert.Contains(t, sess2Prefix, "User prefers Neovim.",
		"new session must see curated context facts immediately")

	// Phase 5: Clean shutdown and no resource/goroutine leaks.
	if rtClosed.CompareAndSwap(false, true) {
		require.NoError(t, rt.Close())
	}
	if storeClosed.CompareAndSwap(false, true) {
		require.NoError(t, recallStore.Close())
	}
	assert.Zero(t, extractProv.inFlight.Load(), "extractor must have no in-flight calls after runtime close")
}
