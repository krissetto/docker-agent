package runtime

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/memory"
	"github.com/docker/docker-agent/pkg/memory/database/sqlite"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/subagent"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/chathistory"
	"github.com/docker/docker-agent/pkg/tools/builtin/recallmemory"
)

// Exercise the runtime's actual child inbox, settlement, workers, pins and tools,
// with one SQLite recall file opened independently for each configured agent.
func TestRecallAcrossSpawnedTeam(t *testing.T) {
	ctx := t.Context()
	workspace := t.TempDir()
	recallPath := filepath.Join(t.TempDir(), "recall.db")
	sessions := coordinationSQLite(t)
	outbox := sessions.(session.RecallOutboxStore)
	const source = "kit/hackerspace.yaml"
	names := []string{"root", "orchestrator", "dev-team"}

	var agents []*agent.Agent
	for i, name := range names {
		store, err := sqlite.NewRecallStore(recallPath)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		model := &multiRunProvider{mockProvider: &mockProvider{id: "test/chat"}, build: func() chat.MessageStream {
			return newStreamBuilder().AddContent("Parcel answer from "+name).AddStopWithUsage(1, 1).Build()
		}}
		// All three agents independently extract the same keys, but with distinct values.
		extractor := &fakeRecallModel{id: modelsdev.NewID("test", "extract"), response: fmt.Sprintf(`{"facts":[{"key":"convention","text":"Convention for %s","tier":"context"},{"key":"decision","text":"Decision for %s","tier":"long_term"}]}`, name, name)}
		opts := []agent.Opt{agent.WithModel(model), agent.WithToolSets(chathistory.New(true), recallmemory.New()), agent.WithRecall(&agent.Recall{
			Store: store, Namespace: "one-team", ExtractionModel: extractor, EmbeddingModel: &deterministicEmbeddingProvider{id: modelsdev.NewID("test", "embed")},
			IndexChatHistory: true, ChatHistoryTool: true, CrossThread: true, MemoryRecallTool: true,
		})}
		if i+1 < len(names) {
			opts = append(opts, agent.WithAsyncSubagents(latest.SubagentRef{Agent: names[i+1]}))
		}
		agents = append(agents, agent.New(name, "Test agent", opts...))
	}
	rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(agents...)), WithSessionStore(sessions), WithModelStore(mockModelStoreWithLimit{limit: 100_000}), WithSessionCompaction(false), WithWorkingDir(workspace))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })
	newThread := func(name, dir, origin string) *sessionHandle {
		t.Helper()
		h, err := rt.CreateSession(ctx, session.New(session.WithWorkingDir(dir), session.WithAttributes(map[string]string{"docker-agent.actor.source": origin})), SessionBinding{AgentName: name})
		require.NoError(t, err)
		return h.(*sessionHandle)
	}
	waitForJob := func(id, turn string) {
		t.Helper()
		require.Eventually(t, func() bool {
			jobs, err := outbox.ListRecallJobs(ctx, "", id, session.RecallJobStatusCompleted)
			return err == nil && slices.ContainsFunc(jobs, func(job session.RecallJob) bool { return turn == "" || job.TurnID == turn })
		}, 10*time.Second, 10*time.Millisecond, "recall job did not finish for session %s", id)
	}

	root := newThread("root", workspace, source)
	first, err := root.Snapshot(ctx)
	require.NoError(t, err)
	// Old workspace facts have no trustworthy owner. They must not be inherited.
	require.NoError(t, agents[0].Recall().Store.ApplyFacts(ctx, recallScope(first, agents[0]), "legacy", []memory.FactChange{
		{Key: "old_context", Text: "Convention from legacy store", Tier: memory.TierContext},
		{Key: "old_decision", Text: "Decision from legacy store", Tier: memory.TierLongTerm},
	}))
	recallSubmitAndAwait(t, root, "initial", "Parcel task for root")
	threadIDs := []string{root.ID()}
	var lastNode subagent.NodeID
	for i, name := range names {
		if i > 0 {
			parent, err := session.ReadSessionMetadata(ctx, sessions, threadIDs[i-1])
			require.NoError(t, err)
			nodeID, err := rt.subagents.Spawn(parent, names[i-1], subagent.AllowedSubagent{Agent: name}, "Parcel task for "+name)
			require.NoError(t, err)
			lastNode = nodeID
			node, ok := rt.SubagentTree().Node(nodeID)
			require.True(t, ok)
			threadIDs = append(threadIDs, node.SessionID)
		}
		waitForJob(threadIDs[i], "")
	}
	// Tree routing identifies this nested parent by node ID, unlike the first
	// task (parent session ID). A later explicit message up the tree is not a task.
	follow, err := rt.subagents.sendCommunicationToTree(ctx, threadIDs[1], lastNode, "Parcel follow-up", "follow", subagent.DeliveryNewTurn, "orchestrator")
	require.NoError(t, err)
	require.True(t, follow.Accepted)
	waitForJob(threadIDs[2], "follow")
	leaf, err := session.ReadSessionMetadata(ctx, sessions, threadIDs[2])
	require.NoError(t, err)
	reply, err := rt.handleSendMessage(ctx, leaf, tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"to":"parent","message":"Parcel child update","request_id":"upward","delivery_mode":"new_turn"}`}}, nil, tools.NopRuntime{})
	require.NoError(t, err)
	require.False(t, reply.IsError, reply.Output)
	parentHandle, err := rt.SessionByID(threadIDs[1])
	require.NoError(t, err)
	require.NoError(t, parentHandle.AwaitTurn(ctx, "upward"))
	jobs, err := outbox.ListRecallJobs(ctx, "", threadIDs[1], "")
	require.NoError(t, err)
	assert.False(t, slices.ContainsFunc(jobs, func(job session.RecallJob) bool { return job.TurnID == "upward" }))

	for i, name := range names {
		s, err := newThread(name, workspace, source).Snapshot(ctx)
		require.NoError(t, err)
		pins := s.RecallPinsSnapshot()
		require.Len(t, pins, 1)
		assert.Contains(t, pins[0].Content, "Convention for "+name)
		assert.NotContains(t, pins[0].Content, "Decision for")
		assert.NotContains(t, pins[0].Content, "legacy")
		for j, other := range names {
			if j != i {
				assert.NotContains(t, pins[0].Content, "Convention for "+other)
			}
		}
		res, err := rt.handleRecallMemory(ctx, s, tools.ToolCall{Function: tools.FunctionCall{Name: ToolNameRecallMemory, Arguments: `{"query":"Decision"}`}}, nil, nil)
		require.NoError(t, err)
		require.False(t, res.IsError, res.Output)
		var facts []recallMemorySearchResult
		require.NoError(t, json.Unmarshal([]byte(res.Output), &facts))
		require.Len(t, facts, 1)
		assert.Equal(t, "Decision for "+name, facts[0].Text)
		assert.Equal(t, "hybrid", facts[0].Retrieval, "the fact was embedded in its private collection")
	}

	// All queries use the same database, including the two denied threads.
	history := func(reader *sessionHandle, scope string) []chatHistorySearchResult {
		t.Helper()
		s, err := reader.Snapshot(ctx)
		require.NoError(t, err)
		res, err := rt.handleSearchChatHistory(ctx, s, tools.ToolCall{Function: tools.FunctionCall{Name: ToolNameSearchChatHistory, Arguments: fmt.Sprintf(`{"query":"Parcel","scope":%q,"limit":50}`, scope)}}, nil, nil)
		require.NoError(t, err)
		require.False(t, res.IsError, res.Output)
		var hits []chatHistorySearchResult
		require.NoError(t, json.Unmarshal([]byte(res.Output), &hits))
		return hits
	}
	reader := newThread("root", workspace, source)
	require.Empty(t, history(reader, "current"))
	var contents []string
	for _, hit := range history(reader, "cross_thread") {
		assert.Equal(t, "hybrid", hit.Retrieval, "the turn was embedded in the shared chat collection")
		switch {
		case strings.HasPrefix(hit.Content, "Parcel answer"):
			assert.Equal(t, "assistant", hit.Role)
		case hit.ThreadID == root.ID():
			assert.Equal(t, "user", hit.Role)
		default:
			assert.Equal(t, "agent", hit.Role)
		}
		contents = append(contents, hit.Content)
	}
	expected := []string{"Parcel follow-up", "Parcel answer from dev-team"}
	for _, name := range names {
		expected = append(expected, "Parcel task for "+name, "Parcel answer from "+name)
	}
	assert.ElementsMatch(t, expected, contents)
	assert.Empty(t, history(newThread("root", t.TempDir(), source), "cross_thread"))
	assert.Empty(t, history(newThread("root", workspace, "other.yaml"), "cross_thread"))
}
