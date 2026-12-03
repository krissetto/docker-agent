package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/memory"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
)

type fakeMemoryStore struct {
	mu             sync.Mutex
	facts          map[string]map[string]memory.Fact
	chats          []memory.ChatMessage
	editedChats    []memory.ChatMessage
	forgotten      []struct{ scope, threadID string }
	vectors        []memory.VectorUpdate
	pendingEmbeds  []memory.EmbeddingTarget
	searchHits     []memory.SearchHit
	lastSearchQ    memory.SearchQuery
	applyErr       error
	upsertChatErr  error
	forgetChatErr  error
	searchErr      error
	appliedReqIDs  []string
	appliedChanges [][]memory.FactChange
}

func newFakeMemoryStore() *fakeMemoryStore {
	return &fakeMemoryStore{
		facts: make(map[string]map[string]memory.Fact),
	}
}

func (s *fakeMemoryStore) Context(_ context.Context, scope string, limit int) ([]memory.Fact, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []memory.Fact
	for _, f := range s.facts[scope] {
		if f.Tier == memory.TierContext {
			out = append(out, f)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *fakeMemoryStore) ApplyFacts(_ context.Context, scope, requestID string, changes []memory.FactChange) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.applyErr != nil {
		return s.applyErr
	}
	s.appliedReqIDs = append(s.appliedReqIDs, requestID)
	s.appliedChanges = append(s.appliedChanges, append([]memory.FactChange(nil), changes...))
	if s.facts[scope] == nil {
		s.facts[scope] = make(map[string]memory.Fact)
	}
	for _, ch := range changes {
		prev := s.facts[scope][ch.Key]
		s.facts[scope][ch.Key] = memory.Fact{
			ID:       memory.FactRecordID(scope, ch.Key),
			Key:      ch.Key,
			Text:     ch.Text,
			Category: ch.Category,
			Tier:     ch.Tier,
			Revision: prev.Revision + 1,
		}
	}
	return nil
}

func (s *fakeMemoryStore) GetFact(_ context.Context, scope, key string) (memory.Fact, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m, ok := s.facts[scope]; ok {
		if f, ok := m[key]; ok {
			return f, nil
		}
	}
	return memory.Fact{}, memory.ErrNotFound
}

func (s *fakeMemoryStore) ListFacts(_ context.Context, scope string, opts memory.ListFactsOptions) ([]memory.Fact, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []memory.Fact
	for _, f := range s.facts[scope] {
		if opts.Tier != "" && f.Tier != opts.Tier {
			continue
		}
		if opts.Category != "" && f.Category != opts.Category {
			continue
		}
		out = append(out, f)
	}
	if opts.Limit > 0 && len(out) > opts.Limit {
		out = out[:opts.Limit]
	}
	return out, nil
}

func (s *fakeMemoryStore) UpsertChat(_ context.Context, msg memory.ChatMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.upsertChatErr != nil {
		return s.upsertChatErr
	}
	s.chats = append(s.chats, msg)
	return nil
}

func (s *fakeMemoryStore) EditChat(_ context.Context, msg memory.ChatMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.upsertChatErr != nil {
		return s.upsertChatErr
	}
	s.editedChats = append(s.editedChats, msg)
	return nil
}

func (s *fakeMemoryStore) DeleteChat(_ context.Context, _, _, _ string) error { return nil }

func (s *fakeMemoryStore) ForgetChat(_ context.Context, scope, threadID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.forgetChatErr != nil {
		return s.forgetChatErr
	}
	s.forgotten = append(s.forgotten, struct{ scope, threadID string }{scope: scope, threadID: threadID})
	return nil
}

func (s *fakeMemoryStore) Search(_ context.Context, q memory.SearchQuery) ([]memory.SearchHit, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastSearchQ = q
	if s.searchErr != nil {
		return nil, s.searchErr
	}
	return append([]memory.SearchHit(nil), s.searchHits...), nil
}

func (s *fakeMemoryStore) ListPendingEmbeddingsFor(_ context.Context, _, _ string, _ []string) ([]memory.EmbeddingTarget, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]memory.EmbeddingTarget(nil), s.pendingEmbeds...), nil
}

func (s *fakeMemoryStore) UpsertVectors(_ context.Context, vectors []memory.VectorUpdate) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.vectors = append(s.vectors, vectors...)
	return nil
}

func (s *fakeMemoryStore) Close() error { return nil }

func TestRecallWorker_WakeSafeBeforeStartAndAfterStop(t *testing.T) {
	t.Parallel()

	var nilRT *LocalRuntime
	nilRT.wakeRecallWorker() // must not panic

	w := newRecallWorker(&LocalRuntime{})
	w.wake() // safe before start
	w.wake() // nonblocking when already buffered
	require.NoError(t, w.stop(t.Context()))
	w.wake() // safe after stop
}

func TestRecallWorker_DeleteJobForgetsChatWithoutSession(t *testing.T) {
	t.Parallel()

	memStore := newFakeMemoryStore()
	a := agent.New("root", "test", agent.WithModel(&fakeRecallModel{id: modelsdev.NewID("openai", "gpt-4o-mini")}), agent.WithRecall(&agent.Recall{
		Store:            memStore,
		Namespace:        "ns-delete-test",
		IndexChatHistory: true,
	}))
	tm := team.New(team.WithAgents(a))
	sessStore := session.NewInMemorySessionStore().(*session.InMemorySessionStore)

	rt, err := New(t.Context(), tm, WithSessionStore(sessStore))
	require.NoError(t, err)
	defer func() { _ = rt.Close() }()

	policyID := recallPolicyID(a)
	metaBytes, err := json.Marshal(recallJobMetadata{
		Scope:     "ns-delete-test:/workspace",
		AgentName: "root",
		PolicyID:  policyID,
	})
	require.NoError(t, err)

	err = sessStore.EnqueueRecallJobs(t.Context(), []session.RecallWorkDescriptor{
		{
			JobID:        "del-job-1",
			ScopeKey:     policyID,
			SessionID:    "deleted-session-id",
			Kind:         session.RecallJobKindDelete,
			MetadataJSON: string(metaBytes),
		},
	})
	require.NoError(t, err)

	rt.wakeRecallWorker()

	require.Eventually(t, func() bool {
		memStore.mu.Lock()
		defer memStore.mu.Unlock()
		return len(memStore.forgotten) == 1
	}, 3*time.Second, 20*time.Millisecond)

	memStore.mu.Lock()
	assert.Equal(t, "ns-delete-test:/workspace", memStore.forgotten[0].scope)
	assert.Equal(t, "deleted-session-id", memStore.forgotten[0].threadID)
	memStore.mu.Unlock()
}

func TestRecallWorker_IndexAndExtractAndRetryOnError(t *testing.T) {
	t.Parallel()

	memStore := newFakeMemoryStore()
	extractModel := &fakeRecallModel{
		id:       modelsdev.NewID("openai", "gpt-4o-mini"),
		response: `{"facts":[{"key":"user_os","text":"User runs Linux","category":"env","tier":"long_term"}]}`,
	}
	a := agent.New("root", "test", agent.WithModel(&fakeRecallModel{id: modelsdev.NewID("openai", "gpt-4o-mini")}), agent.WithRecall(&agent.Recall{
		Store:            memStore,
		ExtractionModel:  extractModel,
		Namespace:        "ns-index-test",
		IndexChatHistory: true,
	}))
	tm := team.New(team.WithAgents(a))
	sessStore := session.NewInMemorySessionStore().(*session.InMemorySessionStore)

	sess := session.New()
	sess.AgentName = "root"
	sess.WorkingDir = "/tmp/recall-worker-test"
	msg1 := &session.Message{
		ID:          1,
		AgentName:   "root",
		InputOrigin: session.InputOriginUser,
		Message:     chat.Message{Role: chat.MessageRoleUser, Content: "I run Linux on my workstation."},
	}
	sess.AddMessage(msg1)
	require.NoError(t, sessStore.AddSession(t.Context(), sess))

	rt, err := New(t.Context(), tm, WithSessionStore(sessStore))
	require.NoError(t, err)
	defer func() { _ = rt.Close() }()

	policyID := recallPolicyID(a)
	scope := recallScope(sess, a)
	metaBytes, err := json.Marshal(recallJobMetadata{
		Scope:     scope,
		AgentName: "root",
		PolicyID:  policyID,
		Index:     true,
		Extract:   true,
	})
	require.NoError(t, err)

	// First test retry when extraction fails with a secret in the error string.
	extractModel.streamErr = errors.New("upstream error with AKIAIOSFODNN7EXAMPLE")
	err = sessStore.EnqueueRecallJobs(t.Context(), []session.RecallWorkDescriptor{
		{
			JobID:     "idx-job-retry",
			ScopeKey:  policyID,
			SessionID: sess.ID,
			Kind:      session.RecallJobKindIndex,
			SourceRefs: []session.RecallSourceRef{
				{
					SessionID:   sess.ID,
					MessageID:   1,
					ContentHash: session.RecallMessageContentHash(msg1),
				},
			},
			MetadataJSON: string(metaBytes),
		},
	})
	require.NoError(t, err)
	rt.wakeRecallWorker()

	require.Eventually(t, func() bool {
		jobs, listErr := sessStore.ListRecallJobs(t.Context(), policyID, sess.ID, session.RecallJobStatusPending)
		if listErr != nil || len(jobs) == 0 {
			return false
		}
		return jobs[0].Attempts >= 1 && jobs[0].LastError != ""
	}, 3*time.Second, 20*time.Millisecond)

	jobs, err := sessStore.ListRecallJobs(t.Context(), policyID, sess.ID, session.RecallJobStatusPending)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.NotContains(t, jobs[0].LastError, "AKIAIOSFODNN7EXAMPLE", "retry error must be sanitized")
}

func TestRecallWorker_EditJobUpdatesChatWithoutExtraction(t *testing.T) {
	t.Parallel()

	memStore := newFakeMemoryStore()
	extractModel := &fakeRecallModel{
		id:       modelsdev.NewID("openai", "gpt-4o-mini"),
		response: `{"facts":[{"key":"should_not_run","text":"must not be extracted","tier":"long_term"}]}`,
	}
	a := agent.New("root", "test", agent.WithModel(&fakeRecallModel{id: modelsdev.NewID("openai", "gpt-4o-mini")}), agent.WithRecall(&agent.Recall{
		Store:            memStore,
		ExtractionModel:  extractModel,
		Namespace:        "ns-edit-test",
		IndexChatHistory: true,
	}))
	tm := team.New(team.WithAgents(a))
	sessStore := session.NewInMemorySessionStore().(*session.InMemorySessionStore)

	sess := session.New()
	sess.AgentName = "root"
	sess.WorkingDir = "/tmp/recall-edit-test"
	msgEdit := &session.Message{
		ID:          1,
		AgentName:   "root",
		InputOrigin: session.InputOriginUser,
		Message:     chat.Message{Role: chat.MessageRoleUser, Content: "Edited message text"},
	}
	sess.AddMessage(msgEdit)
	require.NoError(t, sessStore.AddSession(t.Context(), sess))

	rt, err := New(t.Context(), tm, WithSessionStore(sessStore))
	require.NoError(t, err)
	defer func() { _ = rt.Close() }()

	policyID := recallPolicyID(a)
	scope := recallScope(sess, a)
	metaBytes, err := json.Marshal(recallJobMetadata{
		Scope:     scope,
		AgentName: "root",
		PolicyID:  policyID,
		Outcome:   "edit",
		Index:     true,
		Extract:   true, // worker must force Extract=false for RecallJobKindEdit
	})
	require.NoError(t, err)

	err = sessStore.EnqueueRecallJobs(t.Context(), []session.RecallWorkDescriptor{
		{
			JobID:     "edit-job-1",
			ScopeKey:  policyID,
			SessionID: sess.ID,
			Kind:      session.RecallJobKindEdit,
			SourceRefs: []session.RecallSourceRef{
				{
					SessionID:   sess.ID,
					MessageID:   1,
					ContentHash: session.RecallMessageContentHash(msgEdit),
				},
			},
			MetadataJSON: string(metaBytes),
		},
	})
	require.NoError(t, err)
	rt.wakeRecallWorker()

	require.Eventually(t, func() bool {
		memStore.mu.Lock()
		defer memStore.mu.Unlock()
		return len(memStore.editedChats) == 1
	}, 3*time.Second, 20*time.Millisecond)

	memStore.mu.Lock()
	assert.Equal(t, "Edited message text", memStore.editedChats[0].Content)
	assert.Empty(t, memStore.appliedReqIDs, "edit job must not run fact extraction")
	memStore.mu.Unlock()
}

type plainSessionStore struct {
	session.Store
}

func TestRecallRuntime_RejectsUnsupportedSessionStore(t *testing.T) {
	t.Parallel()

	memStore := newFakeMemoryStore()
	a := agent.New("root", "test", agent.WithModel(&fakeRecallModel{id: modelsdev.NewID("openai", "gpt-4o-mini")}), agent.WithRecall(&agent.Recall{
		Store:            memStore,
		Namespace:        "ns-compat",
		IndexChatHistory: true,
	}))
	tm := team.New(team.WithAgents(a))

	_, err := New(t.Context(), tm, WithSessionStore(plainSessionStore{Store: session.NewInMemorySessionStore()}))
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUnsupported)
}
