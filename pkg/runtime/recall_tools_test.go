package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/memory"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

type stubRecallValidatorStore struct {
	*session.InMemorySessionStore

	validByKey map[string]bool
}

func (s *stubRecallValidatorStore) ValidateRecallSource(_ context.Context, ref session.RecallSourceRef) (bool, error) {
	key := ref.SessionID + ":" + ref.ContentHash
	if ok, exists := s.validByKey[key]; exists {
		return ok, nil
	}
	return false, nil
}

func TestSearchChatHistory_ThreadDefaultFTSAndRevalidation(t *testing.T) {
	t.Parallel()

	memStore := newFakeMemoryStore()
	failingEmbed := &fakeRecallModel{
		id:       modelsdev.NewID("openai", "text-embedding-3-small"),
		embedErr: errors.New("embedding service unavailable"),
	}
	a := agent.New("root", "test", agent.WithModel(&fakeRecallModel{id: modelsdev.NewID("openai", "gpt-4o-mini")}), agent.WithRecall(&agent.Recall{
		Store:           memStore,
		EmbeddingModel:  failingEmbed,
		Namespace:       "ns-tools",
		ChatHistoryTool: true,
		CrossThread:     false,
	}))
	tm := team.New(team.WithAgents(a))

	sess := session.New()
	sess.AgentName = "root"
	sess.WorkingDir = "/tmp/recall-tools-test"

	validatorStore := &stubRecallValidatorStore{
		InMemorySessionStore: session.NewInMemorySessionStore().(*session.InMemorySessionStore),
		validByKey: map[string]bool{
			sess.ID + ":hash-valid": true,
			sess.ID + ":hash-stale": false,
		},
	}
	require.NoError(t, validatorStore.AddSession(t.Context(), sess))

	memStore.searchHits = []memory.SearchHit{
		{
			Kind:      memory.KindChat,
			ThreadID:  sess.ID,
			MessageID: "1",
			Content:   "Valid matching message",
			Score:     0.9,
			Metadata:  map[string]string{"scope": recallScope(sess, a), "source_hash": "hash-valid"},
		},
		{
			Kind:      memory.KindChat,
			ThreadID:  sess.ID,
			MessageID: "2",
			Content:   "Stale deleted message",
			Score:     0.8,
			Metadata:  map[string]string{"scope": recallScope(sess, a), "source_hash": "hash-stale"},
		},
		{
			Kind:      memory.KindChat,
			ThreadID:  "other-thread",
			MessageID: "3",
			Content:   "Other thread message",
			Score:     0.7,
			Metadata:  map[string]string{"scope": recallScope(sess, a), "source_hash": "hash-valid"},
		},
	}

	rt, err := New(t.Context(), tm, WithSessionStore(validatorStore))
	require.NoError(t, err)
	defer func() { _ = rt.Close() }()

	// Cross-thread must be denied when CrossThread is false.
	res, err := rt.handleSearchChatHistory(t.Context(), sess, tools.ToolCall{
		Function: tools.FunctionCall{
			Name:      ToolNameSearchChatHistory,
			Arguments: `{"query":"matching","scope":"cross_thread"}`,
		},
	}, nil, nil)
	require.NoError(t, err)
	assert.True(t, res.IsError)

	// Unknown scope must be rejected.
	res, err = rt.handleSearchChatHistory(t.Context(), sess, tools.ToolCall{
		Function: tools.FunctionCall{
			Name:      ToolNameSearchChatHistory,
			Arguments: `{"query":"matching","scope":"global"}`,
		},
	}, nil, nil)
	require.NoError(t, err)
	assert.True(t, res.IsError)

	// Default thread search succeeds via FTS even though embedding failed,
	// and drops stale + other-thread hits.
	res, err = rt.handleSearchChatHistory(t.Context(), sess, tools.ToolCall{
		Function: tools.FunctionCall{
			Name:      ToolNameSearchChatHistory,
			Arguments: `{"query":"matching","limit":50}`,
		},
	}, nil, nil)
	require.NoError(t, err)
	assert.False(t, res.IsError)
	assert.Nil(t, memStore.lastSearchQ.VectorQueries, "must fall back to FTS when embedding fails")
	assert.Equal(t, sess.ID, memStore.lastSearchQ.ThreadID)

	var hits []chatHistorySearchResult
	require.NoError(t, json.Unmarshal([]byte(res.Output), &hits))
	require.Len(t, hits, 1)
	assert.Equal(t, "1", hits[0].MessageID)
	assert.Equal(t, "Valid matching message", hits[0].Content)
}

func TestSearchChatHistory_DeniesWhenValidatorUnavailable(t *testing.T) {
	t.Parallel()

	memStore := newFakeMemoryStore()
	a := agent.New("root", "test", agent.WithModel(&fakeRecallModel{id: modelsdev.NewID("openai", "gpt-4o-mini")}), agent.WithRecall(&agent.Recall{
		Store:           memStore,
		Namespace:       "ns-noval",
		ChatHistoryTool: true,
	}))
	tm := team.New(team.WithAgents(a))
	rt, err := New(t.Context(), tm, WithSessionStore(struct{ session.Store }{session.NewInMemorySessionStore()}))
	require.NoError(t, err)
	defer func() { _ = rt.Close() }()

	sess := session.New()
	sess.AgentName = "root"
	sess.WorkingDir = "/tmp/recall-tools-test"

	res, err := rt.handleSearchChatHistory(t.Context(), sess, tools.ToolCall{
		Function: tools.FunctionCall{
			Name:      ToolNameSearchChatHistory,
			Arguments: `{"query":"hello"}`,
		},
	}, nil, nil)
	require.NoError(t, err)
	assert.True(t, res.IsError, "must deny chat history search when source validator is unavailable")
}

func TestRecallMemory_RevalidatesFactsAndBoundsResults(t *testing.T) {
	t.Parallel()

	memStore := newFakeMemoryStore()
	a := agent.New("root", "test", agent.WithModel(&fakeRecallModel{id: modelsdev.NewID("openai", "gpt-4o-mini")}), agent.WithRecall(&agent.Recall{
		Store:            memStore,
		Namespace:        "ns-mem",
		MemoryRecallTool: true,
	}))
	tm := team.New(team.WithAgents(a))

	sess := session.New()
	sess.AgentName = "root"
	sess.WorkingDir = "/tmp/recall-mem-test"

	rt, err := New(t.Context(), tm)
	require.NoError(t, err)
	defer func() { _ = rt.Close() }()

	scope := recallFactScope(sess, a)
	rev0 := int64(0)
	require.NoError(t, memStore.ApplyFacts(t.Context(), scope, "req-1", []memory.FactChange{
		{Op: memory.FactOpUpsert, Key: "fresh", Text: "Fresh fact", Category: "pref", Tier: memory.TierLongTerm, ExpectedRevision: &rev0},
	}))

	memStore.searchHits = []memory.SearchHit{
		{Kind: memory.KindFact, Key: "fresh", Content: "Fresh fact", Revision: 1, Score: 0.95},
		{Kind: memory.KindFact, Key: "fresh", Content: "Stale revision", Revision: 99, Score: 0.90},
		{Kind: memory.KindFact, Key: "deleted", Content: "Deleted fact", Revision: 1, Score: 0.85},
	}

	res, err := rt.handleRecallMemory(t.Context(), sess, tools.ToolCall{
		Function: tools.FunctionCall{
			Name:      ToolNameRecallMemory,
			Arguments: `{"query":"fresh","limit":100}`,
		},
	}, nil, nil)
	require.NoError(t, err)
	assert.False(t, res.IsError)
	assert.Equal(t, memory.KindFact, memStore.lastSearchQ.Kind)
	require.Equal(t, memory.TierLongTerm, memStore.lastSearchQ.Tier)
	assert.LessOrEqual(t, memStore.lastSearchQ.Limit, recallToolMaxLimit*2)

	var results []recallMemorySearchResult
	require.NoError(t, json.Unmarshal([]byte(res.Output), &results))
	require.Len(t, results, 1)
	assert.Equal(t, "fresh", results[0].Key)
	assert.Equal(t, "Fresh fact", results[0].Text)
}

func TestCrossThreadRecallRequiresTheSameSourceAndWorkspace(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	store := newFakeMemoryStore()
	model := &fakeRecallModel{id: modelsdev.NewID("test", "chat")}
	reader := agent.New("reader", "", agent.WithModel(model), agent.WithRecall(&agent.Recall{Store: store, Namespace: "trusted", ChatHistoryTool: true, CrossThread: true}))
	writer := agent.New("writer", "", agent.WithModel(model), agent.WithRecall(&agent.Recall{Store: store, Namespace: "trusted", IndexChatHistory: true}))
	sessionStore := session.NewInMemorySessionStore().(*session.InMemorySessionStore)
	source := func(name, dir, origin string) *session.Session {
		s := session.New(session.WithWorkingDir(dir))
		s.AgentName = name
		s.SetAttribute("docker-agent.actor.source", origin)
		require.NoError(t, sessionStore.AddSession(t.Context(), s))
		return s
	}
	current := source("reader", workspace, "team-A")
	for _, tc := range []struct {
		text, workspace, origin string
		opt                     bool
	}{{"shared from writer", workspace, "team-A", true}, {"other workspace", t.TempDir(), "team-A", true}, {"different source", workspace, "team-B", true}, {"unbound record", workspace, "team-A", false}} {
		s := source("writer", tc.workspace, tc.origin)
		m := session.UserMessage(tc.text)
		m.InputOrigin = session.InputOriginUser
		id, err := sessionStore.AddMessage(t.Context(), s.ID, m)
		require.NoError(t, err)
		hit := memory.SearchHit{ThreadID: s.ID, MessageID: strconv.FormatInt(id, 10), Kind: memory.KindChat, Content: tc.text, Revision: 1, Metadata: map[string]string{"role": "user", "source_hash": session.RecallMessageContentHash(m)}}
		if tc.opt {
			hit.Metadata["scope"] = recallScope(current, reader)
			hit.Metadata["policy_id"] = recallPolicyID(writer)
		} // a malicious backend returning a hit across partitions must not leak text
		store.searchHits = append(store.searchHits, hit)
	}
	rt, err := New(t.Context(), team.New(team.WithAgents(reader, writer)), WithSessionStore(sessionStore))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })
	search := func(args string) []chatHistorySearchResult {
		res, err := rt.handleSearchChatHistory(t.Context(), current, tools.ToolCall{Function: tools.FunctionCall{Name: ToolNameSearchChatHistory, Arguments: args}}, nil, nil)
		require.NoError(t, err)
		require.False(t, res.IsError, res.Output)
		var hits []chatHistorySearchResult
		require.NoError(t, json.Unmarshal([]byte(res.Output), &hits))
		return hits
	}
	require.Empty(t, search(`{"query":"writer"}`))
	hits := search(`{"query":"writer","scope":"cross_thread"}`)
	require.Len(t, hits, 1)
	require.Equal(t, "shared from writer", hits[0].Content)
	require.Equal(t, "user", hits[0].Role)
}
