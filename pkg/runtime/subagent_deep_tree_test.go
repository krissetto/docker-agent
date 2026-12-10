package runtime

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/subagent"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/stretchr/testify/require"
)

type deepTreeCountingStore struct {
	*session.SQLiteSessionStore

	recursiveReads atomic.Int64
	metadataReads  atomic.Int64
	ownReads       atomic.Int64
}

func (s *deepTreeCountingStore) GetSession(ctx context.Context, id string) (*session.Session, error) {
	s.recursiveReads.Add(1)
	return s.SQLiteSessionStore.GetSession(ctx, id)
}

func (s *deepTreeCountingStore) GetSessionMetadata(ctx context.Context, id string) (*session.Session, error) {
	s.metadataReads.Add(1)
	return s.SQLiteSessionStore.GetSessionMetadata(ctx, id)
}

func (s *deepTreeCountingStore) GetSessionOwnHistory(ctx context.Context, id string) (*session.Session, error) {
	s.ownReads.Add(1)
	return s.SQLiteSessionStore.GetSessionOwnHistory(ctx, id)
}

func (s *deepTreeCountingStore) resetCounts() {
	s.recursiveReads.Store(0)
	s.metadataReads.Store(0)
	s.ownReads.Store(0)
}

type deepTreeFixture struct {
	store          *deepTreeCountingStore
	rt             *LocalRuntime
	tm             *team.Team
	root           *session.Session
	orchSessionID  string
	orchNodeID     subagent.NodeID
	idleOrchNodeID subagent.NodeID
	idleOrchSessID string
	leafSess       *session.Session
	snapshot       subagent.Snapshot
}

func buildDeepTreeFixture(tb testing.TB, orchCount, leafPerOrch int) *deepTreeFixture {
	tb.Helper()
	ctx := tb.Context()

	rawStore, err := sqlitestore.New(ctx, filepath.Join(tb.TempDir(), "deep-tree.db"))
	require.NoError(tb, err)
	tb.Cleanup(func() { require.NoError(tb, rawStore.Close()) })

	sqliteStore, ok := rawStore.(*session.SQLiteSessionStore)
	require.True(tb, ok, "expected *session.SQLiteSessionStore")
	store := &deepTreeCountingStore{SQLiteSessionStore: sqliteStore}

	tm := team.New(team.WithAgents(
		agent.New("root", "prompt", agent.WithModel(coordinationReply("ok")), agent.WithAsyncSubagents(latest.SubagentRef{Agent: "orchestrator"})),
		agent.New("orchestrator", "prompt", agent.WithModel(coordinationReply("ok")), agent.WithAsyncSubagents(latest.SubagentRef{Agent: "worker"})),
		agent.New("worker", "prompt", agent.WithModel(coordinationReply("ok"))),
	))

	rt, err := NewLocalRuntime(ctx, tm, WithSessionStore(store), WithSessionCompaction(false), WithModelStore(mockModelStore{}))
	require.NoError(tb, err)
	tb.Cleanup(func() { require.NoError(tb, rt.Close()) })

	root := session.New(session.WithID("root-sess"), session.WithAgentName("root"))
	root.SetAttribute(SessionAgentAttribute, "root")
	root.SetAttribute(SessionAgentIDAttribute, configuredAgentID(tm, "root"))
	root.SetAttribute(SessionDelegationAttribute, "true")
	payload := strings.Repeat("tool output payload line for realistic session history\n", 32)
	for i := range 6 {
		root.AddMessage(session.UserMessage(fmt.Sprintf("root turn %d", i)))
		root.AddMessage(session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleAssistant, Content: payload}))
	}
	require.NoError(tb, store.AddSession(ctx, root))

	rootNodeID := subagent.SessionRootID(root.ID)
	var orchSnapshots []subagent.NodeSnapshot
	var firstOrchID string
	var firstOrchNode subagent.NodeID
	var idleOrchID string
	var idleOrchNode subagent.NodeID
	var lastLeaf *session.Session

	for o := range orchCount {
		orchSessID := fmt.Sprintf("orch-%02d", o)
		orchNodeID := subagent.NodeID(fmt.Sprintf("o%04d", o))
		state := subagent.NodeStopped
		if o == orchCount-1 {
			state = subagent.NodeIdle
			idleOrchID = orchSessID
			idleOrchNode = orchNodeID
		}
		if o == 0 {
			firstOrchID = orchSessID
			firstOrchNode = orchNodeID
		}

		orch := session.New(session.WithID(orchSessID), session.WithParentID(root.ID), session.WithAgentName("orchestrator"), session.WithAsyncSubagent(true))
		orch.SetAttribute(SessionAgentAttribute, "orchestrator")
		orch.SetAttribute(SessionAgentIDAttribute, configuredAgentID(tm, "orchestrator"))
		orch.SetAttribute(SessionParentAgentAttribute, "root")
		orch.SetAttribute(SessionParentAgentIDAttribute, configuredAgentID(tm, "root"))
		for m := range 5 {
			orch.AddMessage(session.UserMessage(fmt.Sprintf("orch %d task %d", o, m)))
			orch.AddMessage(session.NewAgentMessage("orchestrator", &chat.Message{Role: chat.MessageRoleAssistant, Content: fmt.Sprintf("orch-%02d-final-%d\n%s", o, m, payload)}))
		}
		orchNode := subagent.Node{ID: orchNodeID, Parent: rootNodeID, SessionID: orchSessID, Agent: "orchestrator", Name: "orchestrator", State: state}
		orchRec := session.ChildRecord{RootSessionID: root.ID, ParentSessionID: root.ID, Node: orchNode, Revision: 1}
		require.NoError(tb, store.AdmitChild(ctx, session.ChildAdmission{Child: orch, Record: orchRec}))

		var leafSnapshots []subagent.NodeSnapshot
		for l := range leafPerOrch {
			leafSessID := fmt.Sprintf("leaf-%02d-%02d", o, l)
			leafNodeID := subagent.NodeID(fmt.Sprintf("l%02d%02d", o, l))
			leaf := session.New(session.WithID(leafSessID), session.WithParentID(orchSessID), session.WithAgentName("worker"), session.WithAsyncSubagent(true))
			leaf.SetAttribute(SessionAgentAttribute, "worker")
			leaf.SetAttribute(SessionAgentIDAttribute, configuredAgentID(tm, "worker"))
			leaf.SetAttribute(SessionParentAgentAttribute, "orchestrator")
			leaf.SetAttribute(SessionParentAgentIDAttribute, configuredAgentID(tm, "orchestrator"))
			for m := range 4 {
				leaf.AddMessage(session.UserMessage(fmt.Sprintf("leaf %d-%d step %d", o, l, m)))
				leaf.AddMessage(session.NewAgentMessage("worker", &chat.Message{Role: chat.MessageRoleAssistant, Content: payload}))
			}
			leafNode := subagent.Node{ID: leafNodeID, Parent: orchNodeID, SessionID: leafSessID, Agent: "worker", Name: "worker", State: subagent.NodeStopped}
			leafRec := session.ChildRecord{RootSessionID: root.ID, ParentSessionID: orchSessID, Node: leafNode, Revision: 1}
			require.NoError(tb, store.AdmitChild(ctx, session.ChildAdmission{Child: leaf, Record: leafRec}))
			leafSnapshots = append(leafSnapshots, subagent.NodeSnapshot{Node: leafNode})
			lastLeaf = leaf
		}
		orchSnapshots = append(orchSnapshots, subagent.NodeSnapshot{Node: orchNode, Children: leafSnapshots})
	}

	// Register root and orchestrators in subagentManager without keeping drivers resident
	// for the stopped/evicted orchestrators so readChild & ensureChildDriver hit the store.
	rt.subagents.mu.Lock()
	rt.subagents.ensureSessionLocked(root, "root", "")
	for _, snap := range orchSnapshots {
		node := snap.Node
		require.NoError(tb, rt.subagents.tree.Add(node))
		rec := session.ChildRecord{RootSessionID: root.ID, ParentSessionID: root.ID, Node: node, Revision: 1}
		rt.subagents.children[node.ID] = &childRecord{
			name:            node.Name,
			parentSession:   root.ID,
			parentAgentName: "root",
			sessionID:       node.SessionID,
			durable:         rec,
		}
	}
	rt.subagents.mu.Unlock()

	snapshot := subagent.Snapshot{
		Version: subagent.SnapshotVersion,
		Root:    rootNodeID,
		Nodes: []subagent.NodeSnapshot{{
			Node:     subagent.Node{ID: rootNodeID, Agent: "root", State: subagent.NodeIdle},
			Children: orchSnapshots,
		}},
	}

	return &deepTreeFixture{
		store:          store,
		rt:             rt,
		tm:             tm,
		root:           root,
		orchSessionID:  firstOrchID,
		orchNodeID:     firstOrchNode,
		idleOrchNodeID: idleOrchNode,
		idleOrchSessID: idleOrchID,
		leafSess:       lastLeaf,
		snapshot:       snapshot,
	}
}

func TestSubagentDeepTreeAvoidsRecursiveHydration(t *testing.T) {
	fx := buildDeepTreeFixture(t, 6, 10) // 66 stopped/idle sub-sessions across 3 levels
	ctx := t.Context()

	t.Run("admitChildAttempt", func(t *testing.T) {
		fx.store.resetCounts()
		target, err := fx.tm.Agent("orchestrator")
		require.NoError(t, err)
		child := newSubSession(fx.root, SubSessionConfig{AgentName: "orchestrator", NonInteractive: true, PinAgent: true}, target)
		child.AsyncSubagent = true
		id, err := fx.rt.subagents.admitChildAttempt(ctx, fx.root, child, target, subagent.AllowedSubagent{Agent: "orchestrator", Name: "orchestrator"}, "new task", true, fx.tm)
		require.NoError(t, err)
		require.NotEmpty(t, id)
		require.Zero(t, fx.store.recursiveReads.Load(), "admitChildAttempt must not recursively hydrate parent tree via GetSession")
		require.GreaterOrEqual(t, fx.store.metadataReads.Load(), int64(1))
	})

	t.Run("readChild", func(t *testing.T) {
		fx.store.resetCounts()
		rec, err := fx.rt.subagents.readChild(fx.root.ID, fx.orchNodeID)
		require.NoError(t, err)
		require.Contains(t, rec.result, "orch-00-final-4")
		require.Zero(t, fx.store.recursiveReads.Load(), "readChild must not recursively hydrate child's stopped descendants")
		require.Equal(t, int64(1), fx.store.ownReads.Load())
	})

	t.Run("ensureChildDriver", func(t *testing.T) {
		fx.store.resetCounts()
		require.NoError(t, fx.rt.subagents.ensureChildDriver(ctx, fx.idleOrchNodeID))
		require.Zero(t, fx.store.recursiveReads.Load(), "ensureChildDriver must not recursively hydrate child's stopped descendants")
		require.Equal(t, int64(1), fx.store.ownReads.Load())
	})

	t.Run("preflightRestore", func(t *testing.T) {
		fx.store.resetCounts()
		nodes, err := fx.rt.subagents.preflightRestoreForTeam(ctx, fx.root, fx.snapshot, fx.tm, false)
		require.NoError(t, err)
		require.Len(t, nodes, 66)
		require.Zero(t, fx.store.recursiveReads.Load(), "preflightRestore must not recursively re-hydrate subtrees for every node")
		require.Equal(t, int64(66), fx.store.ownReads.Load())
	})

	t.Run("delegationPolicy", func(t *testing.T) {
		fx.store.resetCounts()
		// Evict idleOrch driver so delegationPolicy walks through store metadata only.
		if d, ok := fx.rt.sessionDrivers.Lookup(fx.idleOrchSessID); ok {
			require.NoError(t, fx.rt.sessionDrivers.ReleaseDriver(ctx, fx.idleOrchSessID, d))
		}
		state, err := fx.rt.delegationRoot(delegationState(fx.leafSess))
		require.NoError(t, err)
		require.True(t, state.hasValue)
		require.Equal(t, "true", state.value)
		require.Zero(t, fx.store.recursiveReads.Load(), "delegationPolicy must read ancestor metadata without recursive hydration")
		require.GreaterOrEqual(t, fx.store.metadataReads.Load(), int64(1))
	})
}

func BenchmarkDeepTreeAdmitChild(b *testing.B) {
	fx := buildDeepTreeFixture(b, 6, 10) // 66 sub-sessions across 3 levels
	target, err := fx.tm.Agent("orchestrator")
	require.NoError(b, err)
	ctx := b.Context()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		child := newSubSession(fx.root, SubSessionConfig{AgentName: "orchestrator", NonInteractive: true, PinAgent: true}, target)
		child.AsyncSubagent = true
		id, err := fx.rt.subagents.admitChildAttempt(ctx, fx.root, child, target, subagent.AllowedSubagent{Agent: "orchestrator", Name: "orchestrator"}, "bench task", true, fx.tm)
		if err != nil {
			b.Fatal(err)
		}
		if d, ok := fx.rt.sessionDrivers.Lookup(child.ID); ok {
			_ = fx.rt.sessionDrivers.ReleaseDriver(ctx, child.ID, d)
		}
		_ = id
	}
}

func BenchmarkDeepTreeReadChild(b *testing.B) {
	fx := buildDeepTreeFixture(b, 6, 10)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec, err := fx.rt.subagents.readChild(fx.root.ID, fx.orchNodeID)
		if err != nil || rec.result == "" {
			b.Fatalf("readChild failed: err=%v result=%q", err, rec.result)
		}
	}
}

func BenchmarkDeepTreeEnsureChildDriver(b *testing.B) {
	fx := buildDeepTreeFixture(b, 6, 10)
	ctx := b.Context()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := fx.rt.subagents.ensureChildDriver(ctx, fx.idleOrchNodeID); err != nil {
			b.Fatal(err)
		}
		if d, ok := fx.rt.sessionDrivers.Lookup(fx.idleOrchSessID); ok {
			_ = fx.rt.sessionDrivers.ReleaseDriver(ctx, fx.idleOrchSessID, d)
		}
	}
}

func BenchmarkDeepTreePreflightRestore(b *testing.B) {
	fx := buildDeepTreeFixture(b, 6, 10)
	ctx := b.Context()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		nodes, err := fx.rt.subagents.preflightRestoreForTeam(ctx, fx.root, fx.snapshot, fx.tm, false)
		if err != nil || len(nodes) != 66 {
			b.Fatalf("preflightRestore failed: err=%v len=%d", err, len(nodes))
		}
	}
}
