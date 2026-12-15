package runtime

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	latest "github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/subagent"
)

func TestLargeSessionMetadataSnapshotSkipsMessages(t *testing.T) {
	t.Parallel()

	sess := session.New(
		session.WithTitle("large-root"),
		session.WithWorkingDir("/tmp/work"),
		session.WithSafetyPolicy(session.SafetyPolicyBalanced),
	)
	sess.AgentName = "root"
	sess.ParentID = ""
	sess.ExcludedTools = []string{"dangerous_tool"}
	sess.SetAttribute(SessionAgentAttribute, "root")

	const numMessages = 5000
	for i := range numMessages {
		sess.AddMessage(&session.Message{
			AgentName: "root",
			Message: chat.Message{
				Role:    chat.MessageRoleUser,
				Content: fmt.Sprintf("message payload %d with some realistic text content", i),
			},
			TurnID:   fmt.Sprintf("turn-%d", i),
			Accepted: true,
		})
	}

	d := &sessionDriver{sess: sess}

	start := time.Now()
	meta := d.sessionMeta()
	elapsed := time.Since(start)

	require.NotNil(t, meta)
	assert.Equal(t, sess.ID, meta.ID)
	assert.Equal(t, "large-root", meta.Title)
	assert.Equal(t, "root", meta.AgentName)
	assert.Equal(t, session.SafetyPolicyBalanced, meta.SafetyPolicy)
	assert.Equal(t, []string{"dangerous_tool"}, meta.ExcludedTools)
	assert.Equal(t, "root", meta.AttributesSnapshot()[SessionAgentAttribute])
	assert.Zero(t, meta.ItemCount(), "metadata snapshot must not copy message history")
	assert.Less(t, elapsed, 50*time.Millisecond, "metadata snapshot should be O(1)")
}

func TestRefreshExecutionInputIncrementalAndCompactionReset(t *testing.T) {
	t.Parallel()

	sess := session.New(session.WithSafetyPolicy(session.SafetyPolicyBalanced))
	const initialCount = 5000
	for i := range initialCount {
		sess.AddMessage(&session.Message{
			AgentName: "root",
			Message: chat.Message{
				Role:    chat.MessageRoleUser,
				Content: fmt.Sprintf("msg-%d", i),
			},
			TurnID:   fmt.Sprintf("t-%d", i),
			Accepted: true,
		})
	}
	// Add a pending message at the tail.
	sess.AddMessage(&session.Message{
		AgentName: "root",
		Message: chat.Message{
			Role:    chat.MessageRoleUser,
			Content: "pending-turn",
		},
		TurnID:   "t-pending",
		Accepted: true,
		Pending:  true,
	})

	d := newTestOwnerDriver(t, sess)
	scratch := sess.Clone()
	identity := executionIdentity{
		driver:     d,
		generation: d.generation,
		refresh:    &executionRefreshState{},
	}
	ctx := context.WithValue(context.Background(), executionIdentityKey{}, identity)

	// 1. First refresh initializes watermark at the pending message.
	require.NoError(t, refreshExecutionInput(ctx, scratch))
	assert.Equal(t, initialCount, identity.refresh.cursor, "cursor should stop at earliest pending message")

	// 2. Promote the pending message and append a new accepted message.
	require.NoError(t, d.ownerCall(ctx, func() error {
		assert.True(t, d.sess.PromotePendingUserMessageByTurnID("t-pending"))
		d.sess.AddMessage(&session.Message{
			AgentName: "root",
			Message: chat.Message{
				Role:    chat.MessageRoleUser,
				Content: "new-after-pending",
			},
			TurnID:   "t-new",
			Accepted: true,
		})
		return nil
	}))

	start := time.Now()
	require.NoError(t, refreshExecutionInput(ctx, scratch))
	elapsed := time.Since(start)
	assert.Less(t, elapsed, 50*time.Millisecond, "incremental refresh should be fast")
	assert.Equal(t, initialCount+2, identity.refresh.cursor)

	// Verify both promoted and new messages are present and non-pending in scratch.
	var foundPromoted, foundNew bool
	for _, item := range scratch.MessagesSnapshot() {
		if item.Message == nil {
			continue
		}
		if item.Message.TurnID == "t-pending" {
			foundPromoted = !item.Message.Pending
		}
		if item.Message.TurnID == "t-new" {
			foundNew = item.Message.Accepted && !item.Message.Pending
		}
	}
	assert.True(t, foundPromoted, "pending message should be promoted in scratch")
	assert.True(t, foundNew, "new accepted message should be added to scratch")

	// 3. Simulate compaction/truncation replacing history with a shorter list.
	require.NoError(t, d.ownerCall(ctx, func() error {
		d.sess.RestoreHistoryItems([]session.Item{
			{Summary: "compacted summary"},
			{Message: &session.Message{
				AgentName: "root",
				Message:   chat.Message{Role: chat.MessageRoleUser, Content: "post-compact"},
				TurnID:    "t-post-compact",
				Accepted:  true,
			}},
		})
		return nil
	}))
	require.NoError(t, refreshExecutionInput(ctx, scratch))
	assert.Equal(t, 2, identity.refresh.cursor, "cursor should reset safely after compaction")
	var foundPostCompact bool
	for _, item := range scratch.MessagesSnapshot() {
		if item.Message != nil && item.Message.TurnID == "t-post-compact" {
			foundPostCompact = true
		}
	}
	assert.True(t, foundPostCompact, "post-compaction message must be synced after cursor reset")
}

func newTestOwnerDriver(t *testing.T, sess *session.Session) *sessionDriver {
	t.Helper()
	d := &sessionDriver{
		identityID: sess.ID,
		sess:       sess,
		generation: 1,
		ownerCommands: make(chan *sessionOwnerCommand, 16),
		ownerDone:  make(chan struct{}),
	}
	go func() {
		defer close(d.ownerDone)
		for cmd := range d.ownerCommands {
			cmd.done <- cmd.apply()
		}
	}()
	t.Cleanup(func() {
		close(d.ownerCommands)
		<-d.ownerDone
	})
	return d
}

func TestStoppedChildHistoryEvictionAndLazyReload(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := session.NewInMemorySessionStore()

	child := session.New(session.WithTitle("child-1"))
	child.ParentID = "root-1"
	for i := range 20 {
		child.AddMessage(&session.Message{
			AgentName: "worker",
			Message:   chat.Message{Role: chat.MessageRoleUser, Content: fmt.Sprintf("step-%d", i)},
			TurnID:    fmt.Sprintf("turn-%d", i),
			Accepted:  true,
		})
	}
	require.NoError(t, store.AddSession(ctx, child.Clone()))

	hub := newSessionEventHubWithLimits(defaultSessionEventReplayCapacity, 1<<20)
	hub.Publish(child.ID, StreamStarted(child.ID, "worker"))
	hub.Publish(child.ID, AgentChoice("worker", "hello", ""))
	hub.mu.Lock()
	assert.NotEmpty(t, hub.replay[child.ID])
	seqBefore := hub.nextSeq[child.ID]
	hub.mu.Unlock()

	d := newTestOwnerDriver(t, child)
	d.r = &LocalRuntime{sessionStore: store, sessionEvents: hub}

	// Evict stopped child history and clear replay buffer.
	d.evictHistoryIfPersisted()
	hub.ClearReplay(child.ID)

	d.mu.Lock()
	assert.Equal(t, 0, d.sess.ItemCount(), "evicted child should have 0 in-memory messages")
	assert.NotNil(t, d.history, "evicted child should retain deferred history marker")
	assert.Equal(t, 20, d.historyPositionLocked(), "history position should still report 20")
	d.mu.Unlock()

	hub.mu.Lock()
	assert.Empty(t, hub.replay[child.ID], "replay buffer should be cleared")
	assert.Equal(t, seqBefore, hub.nextSeq[child.ID], "sequence number must be preserved for gap detection")
	hub.mu.Unlock()

	// Transparent lazy-reload via ensureHistory.
	require.NoError(t, d.ensureHistory(ctx))
	d.mu.Lock()
	assert.Equal(t, 20, d.sess.ItemCount(), "ensureHistory should transparently reload all 20 messages")
	assert.Nil(t, d.history)
	d.mu.Unlock()
}

func TestSubagentManagerIndexedScale1365(t *testing.T) {
	t.Parallel()

	m := &subagentManager{
		r:                &LocalRuntime{},
		tree:             subagent.NewTree(),
		sessions:         map[string]*sessionSubagents{},
		children:         map[subagent.NodeID]*childRecord{},
		sessionToNode:    map[string]subagent.NodeID{},
		childrenByParent: map[string]map[subagent.NodeID]*childRecord{},
	}

	const totalNodes = 1365
	rootSessID := "root-session"

	// Build a 4-level tree (1 + 4 + 16 + 64 + 256 + 1024 = 1365 nodes under root).
	m.mu.Lock()
	parentQueue := []string{rootSessID}
	created := 0
	for created < totalNodes {
		parentSess := parentQueue[0]
		parentQueue = parentQueue[1:]
		for branch := 0; branch < 4 && created < totalNodes; branch++ {
			created++
			nodeID := subagent.NodeID(fmt.Sprintf("%05x", created))
			sessID := fmt.Sprintf("child-sess-%05d", created)
			state := subagent.NodeIdle
			if created%3 == 0 {
				state = subagent.NodeStopped
			}
			rec := &childRecord{
				name:          fmt.Sprintf("worker-%d", created),
				parentSession: parentSess,
				sessionID:     sessID,
				durable: session.ChildRecord{
					RootSessionID:   rootSessID,
					ParentSessionID: parentSess,
					Node: subagent.Node{
						ID:        nodeID,
						SessionID: sessID,
						Agent:     "worker",
						State:     state,
					},
				},
			}
			m.putChildLocked(nodeID, rec)
			parentQueue = append(parentQueue, sessID)
		}
	}
	assert.Len(t, m.children, totalNodes)
	assert.Len(t, m.sessionToNode, totalNodes)
	m.mu.Unlock()

	// Verify O(1) / O(depth) lookups at scale.
	start := time.Now()
	for i := 1; i <= totalNodes; i++ {
		sessID := fmt.Sprintf("child-sess-%05d", i)
		id, ok := m.nodeForSession(sessID)
		require.True(t, ok)
		assert.Equal(t, subagent.NodeID(fmt.Sprintf("%05x", i)), id)

		m.mu.Lock()
		assert.Equal(t, rootSessID, m.rootSessionLocked(sessID))
		assert.GreaterOrEqual(t, m.sessionDepthLocked(sessID), 1)
		m.mu.Unlock()
	}
	assert.Less(t, time.Since(start), 200*time.Millisecond, "1365 indexed lookups should be fast")

	// Verify listDirectChildren uses childrenByParent.
	direct, _, err := m.listDirectChildren(rootSessID, "", 50)
	require.NoError(t, err)
	assert.Len(t, direct, 3, "root has 4 direct children, 1 of which (index 3) is stopped")

	// Verify canMessageTarget with tree access does direct lookup without listRootTree.
	sender := &session.Session{ID: "child-sess-00001"}
	treeAccess := &latest.SubagentAccessConfig{SendMessage: latest.SubagentAccessTree}
	assert.True(t, m.canMessageTarget(context.Background(), sender, "00002", treeAccess))
	assert.False(t, m.canMessageTarget(context.Background(), sender, "00003", treeAccess), "stopped node must not be messageable")
	assert.False(t, m.canMessageTarget(context.Background(), sender, "00001", treeAccess), "self must not be messageable")

	// Verify deleteChildLocked cleans up all indexes.
	m.mu.Lock()
	m.deleteChildLocked("00002")
	_, existsNode := m.children["00002"]
	_, existsSess := m.sessionToNode["child-sess-00002"]
	_, existsByParent := m.childrenByParent[rootSessID]["00002"]
	m.mu.Unlock()
	assert.False(t, existsNode)
	assert.False(t, existsSess)
	assert.False(t, existsByParent)
}

func TestIdleChildHistoryEvictionAndFollowUpResume(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, err := sqlitestore.New(ctx, t.TempDir() + "/sessions.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	root := session.New(session.WithTitle("root"))
	require.NoError(t, store.AddSession(ctx, root))

	child := session.New(session.WithTitle("idle-child"))
	child.ParentID = root.ID
	child.AsyncSubagent = true
	for i := range 10 {
		child.AddMessage(&session.Message{
			AgentName: "worker",
			Message:   chat.Message{Role: chat.MessageRoleUser, Content: fmt.Sprintf("turn-%d", i)},
			TurnID:    fmt.Sprintf("t-%d", i),
			Accepted:  true,
		})
	}
	require.NoError(t, store.AddSession(ctx, child.Clone()))

	hub := newSessionEventHubWithLimits(defaultSessionEventReplayCapacity, 1<<20)
	hub.Publish(child.ID, StreamStarted(child.ID, "worker"))
	hub.Publish(child.ID, AgentChoice("worker", "done", ""))

	d := newTestOwnerDriver(t, child)
	d.phase = sessionIdle
	d.r = &LocalRuntime{sessionStore: store, sessionEvents: hub}

	// Evict settled idle child history & replay (no active subscribers).
	d.evictIdleChildHistoryIfPersisted()

	d.mu.Lock()
	assert.Equal(t, 0, d.sess.ItemCount(), "idle child should have 0 in-memory messages after eviction")
	assert.NotNil(t, d.history)
	assert.Equal(t, 10, d.historyPositionLocked())
	d.mu.Unlock()

	hub.mu.Lock()
	assert.Empty(t, hub.replay[child.ID], "idle child replay should be cleared when no subscribers are attached")
	hub.mu.Unlock()

	// Follow-up resume: ensureHistory reloads prior context, then append follow-up message.
	require.NoError(t, d.ensureHistory(ctx))
	require.NoError(t, d.ownerCall(ctx, func() error {
		d.sess.AddMessage(&session.Message{
			AgentName: "worker",
			Message:   chat.Message{Role: chat.MessageRoleUser, Content: "follow-up"},
			TurnID:    "t-followup",
			Accepted:  true,
		})
		return nil
	}))

	reloaded := d.session()
	require.Equal(t, 11, reloaded.ItemCount(), "follow-up resume must preserve all 10 prior messages + follow-up")
	assert.Equal(t, "follow-up", reloaded.Messages[10].Message.Message.Content)
}

type countingSQLiteViewStore struct {
	*session.SQLiteSessionStore
	recursiveReads  []string
	ownHistoryReads []string
	metadataReads   []string
}

func (s *countingSQLiteViewStore) GetSession(ctx context.Context, id string) (*session.Session, error) {
	s.recursiveReads = append(s.recursiveReads, id)
	return s.SQLiteSessionStore.GetSession(ctx, id)
}

func (s *countingSQLiteViewStore) GetSessionOwnHistory(ctx context.Context, id string) (*session.Session, error) {
	s.ownHistoryReads = append(s.ownHistoryReads, id)
	return s.SQLiteSessionStore.GetSessionOwnHistory(ctx, id)
}

func (s *countingSQLiteViewStore) GetSessionMetadata(ctx context.Context, id string) (*session.Session, error) {
	s.metadataReads = append(s.metadataReads, id)
	return s.SQLiteSessionStore.GetSessionMetadata(ctx, id)
}

func newLazyRestoreFixture(t *testing.T, stoppedCount, idleCount int) (*countingSQLiteViewStore, *session.Session, []string) {
	t.Helper()
	ctx := t.Context()
	raw, err := sqlitestore.New(ctx, t.TempDir() + "/sessions.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	sqlStore := raw.(*session.SQLiteSessionStore)
	store := &countingSQLiteViewStore{SQLiteSessionStore: sqlStore}

	root := session.New(session.WithID("lazy-root"), session.WithAgentName("root"), session.WithAttributes(map[string]string{SessionAgentAttribute: "root"}))
	root.AddMessage(session.UserMessage("root-msg-0"))
	root.AddMessage(session.UserMessage("root-msg-1"))
	require.NoError(t, sqlStore.AddSession(ctx, root))

	rootNodeID := subagent.SessionRootID(root.ID)
	var idleIDs []string
	for i := range stoppedCount {
		id := fmt.Sprintf("stopped-%d", i)
		child := session.New(session.WithID(id), session.WithParentID(root.ID), session.WithAgentName("worker"), session.WithAttributes(map[string]string{SessionAgentAttribute: "worker", SessionParentAgentAttribute: "root"}))
		child.AsyncSubagent = true
		child.AddMessage(session.UserMessage("stopped-msg"))
		require.NoError(t, sqlStore.AdmitChild(ctx, session.ChildAdmission{
			Child: child,
			Record: session.ChildRecord{
				RootSessionID:   root.ID,
				ParentSessionID: root.ID,
				Revision:        1,
				Node:            subagent.Node{ID: subagent.NodeID(id), SessionID: id, Parent: rootNodeID, Agent: "worker", State: subagent.NodeStopped},
			},
		}))
	}
	for i := range idleCount {
		id := fmt.Sprintf("idle-%d", i)
		idleIDs = append(idleIDs, id)
		child := session.New(session.WithID(id), session.WithParentID(root.ID), session.WithAgentName("worker"), session.WithAttributes(map[string]string{SessionAgentAttribute: "worker", SessionParentAgentAttribute: "root"}))
		child.AsyncSubagent = true
		child.AddMessage(session.UserMessage("idle-msg-0"))
		if i == 0 {
			queued := session.UserMessage("queued-work")
			queued.Pending, queued.Accepted, queued.TurnID = true, true, "queued-turn-0"
			child.AddMessage(queued)
		}
		require.NoError(t, sqlStore.AdmitChild(ctx, session.ChildAdmission{
			Child: child,
			Record: session.ChildRecord{
				RootSessionID:   root.ID,
				ParentSessionID: root.ID,
				Revision:        1,
				Node:            subagent.Node{ID: subagent.NodeID(id), SessionID: id, Parent: rootNodeID, Agent: "worker", State: subagent.NodeIdle},
			},
		}))
	}
	return store, root, idleIDs
}

func TestColdRootRestoreUsesOwnHistoryAndLazyDescendants(t *testing.T) {
	ctx := t.Context()
	store, root, idleIDs := newLazyRestoreFixture(t, 15, 5)
	rt, owner := coordinationRuntime(t, store, coordinationReply("root-ok"), coordinationReply("worker-ok"))

	prepared, err := owner.Runtime().(SessionViewPreparer).PrepareSessionView(ctx, root.ID)
	require.NoError(t, err)
	committed, err := prepared.Commit(ctx)
	require.NoError(t, err)

	assert.Empty(t, store.recursiveReads, "cold root restore must not call recursive GetSession")
	assert.Equal(t, []string{root.ID}, store.ownHistoryReads, "only root own history should be loaded eagerly")
	require.Equal(t, 22, committed.Info.Session.ItemCount())
	tree := committed.Info.Session.GetSubagentTree()
	require.NotNil(t, tree)
	require.Len(t, tree.Nodes, 1)
	assert.Len(t, tree.Nodes[0].Children, 20)

	// Idle child driver should have deferred history and preserved queued input.
	childDriver, ok := rt.sessionDrivers.Lookup(idleIDs[0])
	require.True(t, ok)
	childDriver.mu.Lock()
	assert.NotNil(t, childDriver.history, "non-selected idle child should use lazy deferred history")
	assert.Equal(t, 0, childDriver.sess.ItemCount(), "lazy child should not hold messages in memory before demand")
	assert.Len(t, childDriver.pending, 1, "queued input must be preserved on lazy child")
	childDriver.mu.Unlock()

	// Demand-loading via Snapshot transparently hydrates the child's own history.
	childHandle, err := owner.Runtime().SessionByID(idleIDs[0])
	require.NoError(t, err)
	snap, err := childHandle.Snapshot(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, snap.ItemCount())
	assert.Contains(t, store.ownHistoryReads, idleIDs[0])
}

func TestColdChildRestoreUsesOwnHistoryAndLazyRoot(t *testing.T) {
	ctx := t.Context()
	store, root, idleIDs := newLazyRestoreFixture(t, 10, 3)
	rt, owner := coordinationRuntime(t, store, coordinationReply("root-ok"), coordinationReply("worker-ok"))

	targetID := idleIDs[1]
	prepared, err := owner.Runtime().(SessionViewPreparer).PrepareSessionView(ctx, targetID)
	require.NoError(t, err)
	committed, err := prepared.Commit(ctx)
	require.NoError(t, err)

	assert.Empty(t, store.recursiveReads, "cold child restore must not call recursive GetSession")
	assert.Equal(t, []string{targetID}, store.ownHistoryReads, "only selected child own history should be loaded eagerly")
	require.Equal(t, 1, committed.Info.Session.ItemCount())

	// Root driver should have deferred history until accessed.
	rootDriver, ok := rt.sessionDrivers.Lookup(root.ID)
	require.True(t, ok)
	rootDriver.mu.Lock()
	assert.NotNil(t, rootDriver.history, "root should use lazy deferred history when restoring a child")
	assert.Equal(t, 0, rootDriver.sess.ItemCount())
	rootDriver.mu.Unlock()

	// Accessing root Snapshot lazily loads root's own history.
	rootHandle, err := owner.Runtime().SessionByID(root.ID)
	require.NoError(t, err)
	rootSnap, err := rootHandle.Snapshot(ctx)
	require.NoError(t, err)
	assert.Equal(t, 15, rootSnap.ItemCount())
}

func TestSetAttentionUnchangedSkipsPersistAndBroadcast(t *testing.T) {
	t.Parallel()
	store := session.NewInMemorySessionStore()
	rt, owner := coordinationRuntime(t, store, coordinationReply("ok"), coordinationReply("ok"))
	handle := coordinationCreate(t, owner.Runtime(), "attn-root", "")
	driver := handle.(*sessionHandle).driver

	_, sub, unsub := rt.sessionEvents.Subscribe(handle.ID(), 16)
	defer unsub()

	// Calling refreshAttention repeatedly with no interactions should not emit tree events.
	driver.refreshAttention()
	driver.refreshAttention()
	driver.refreshAttention()

	select {
	case ev := <-sub:
		if _, isTree := ev.(*SubagentTreeEvent); isTree {
			t.Fatalf("unexpected SubagentTreeEvent emitted for unchanged attention")
		}
	case <-time.After(30 * time.Millisecond):
	}
}

func TestApplyTreeProjectionSkipsUnchangedSnapshot(t *testing.T) {
	t.Parallel()
	sess := session.New(session.WithID("proj-root"), session.WithAgentName("root"))
	hub := newSessionEventHubWithLimits(defaultSessionEventReplayCapacity, 1<<20)
	d := &sessionDriver{
		sess:       sess,
		identityID: sess.ID,
		events:     hub,
		treeWake:   make(chan struct{}, 1),
	}
	_, sub, unsub := hub.Subscribe(sess.ID, 8)
	defer unsub()

	now := time.Now().UTC()
	snap := subagent.Snapshot{
		Version: subagent.SnapshotVersion,
		Root:    subagent.SessionRootID(sess.ID),
		Nodes: []subagent.NodeSnapshot{{
			Node: subagent.Node{ID: subagent.SessionRootID(sess.ID), Agent: "root", State: subagent.NodeIdle, CreatedAt: now, UpdatedAt: now},
		}},
	}

	d.enqueueTreeProjection(snap)
	require.NoError(t, d.applyTreeProjectionLocked())
	select {
	case ev := <-sub:
		_, ok := ev.(*SubagentTreeEvent)
		require.True(t, ok)
	default:
		t.Fatal("expected initial SubagentTreeEvent")
	}

	// Enqueueing an identical snapshot must not publish a duplicate event.
	d.enqueueTreeProjection(snap)
	require.NoError(t, d.applyTreeProjectionLocked())
	select {
	case ev := <-sub:
		t.Fatalf("unexpected duplicate event: %T", ev)
	default:
	}
}

func TestColdRestoreHydratesEmbeddedSubSessionWhileKeepingAsyncLazy(t *testing.T) {
	ctx := t.Context()

	buildStore := func(t *testing.T) (*countingSQLiteViewStore, string, string, string) {
		t.Helper()
		raw, err := sqlitestore.New(ctx, t.TempDir()+"/sessions.db")
		require.NoError(t, err)
		t.Cleanup(func() { _ = raw.Close() })
		sqlStore := raw.(*session.SQLiteSessionStore)
		store := &countingSQLiteViewStore{SQLiteSessionStore: sqlStore}

		root := session.New(session.WithID("emb-root"), session.WithAgentName("root"), session.WithAttributes(map[string]string{SessionAgentAttribute: "root"}))
		root.AddMessage(session.UserMessage("root-turn"))

		// Synchronous/embedded subsession (NOT in the async subagent tree).
		embedded := session.New(session.WithID("emb-sync"), session.WithParentID(root.ID), session.WithAgentName("worker"))
		embedded.AddMessage(&session.Message{
			AgentName: "worker",
			Message:   chat.Message{Role: chat.MessageRoleAssistant, Content: "sync-result", Cost: 0.42},
		})
		root.AddSubSession(embedded)
		require.NoError(t, sqlStore.AddSession(ctx, root))

		// Async subagent (in the subagent tree, should stay lazy).
		asyncID := "emb-async"
		asyncChild := session.New(session.WithID(asyncID), session.WithParentID(root.ID), session.WithAgentName("worker"), session.WithAttributes(map[string]string{SessionAgentAttribute: "worker", SessionParentAgentAttribute: "root"}))
		asyncChild.AsyncSubagent = true
		asyncChild.AddMessage(session.UserMessage("async-turn"))
		require.NoError(t, sqlStore.AdmitChild(ctx, session.ChildAdmission{
			Child: asyncChild,
			Record: session.ChildRecord{
				RootSessionID:   root.ID,
				ParentSessionID: root.ID,
				Revision:        1,
				Node:            subagent.Node{ID: subagent.NodeID(asyncID), SessionID: asyncID, Parent: subagent.SessionRootID(root.ID), Agent: "worker", State: subagent.NodeIdle},
			},
		}))
		return store, root.ID, embedded.ID, asyncID
	}

	assertEmbeddedHydrated := func(t *testing.T, snap *session.Session, embeddedID, asyncID string) {
		t.Helper()
		var foundEmbedded, foundAsync *session.Session
		for _, item := range snap.Messages {
			if item.SubSession == nil {
				continue
			}
			switch item.SubSession.ID {
			case embeddedID:
				foundEmbedded = item.SubSession
			case asyncID:
				foundAsync = item.SubSession
			}
		}
		require.NotNil(t, foundEmbedded, "embedded subsession must be present")
		assert.Equal(t, 1, foundEmbedded.ItemCount(), "embedded subsession messages must be hydrated")
		assert.InDelta(t, 0.42, foundEmbedded.TotalCost(), 1e-6, "embedded subsession cost must be preserved")
		require.NotNil(t, foundAsync, "async subsession reference must be present")
		assert.Equal(t, 0, foundAsync.ItemCount(), "async subsession must remain ID-only on root")
	}

	t.Run("direct cold root restore", func(t *testing.T) {
		store, rootID, embeddedID, asyncID := buildStore(t)
		_, owner := coordinationRuntime(t, store, coordinationReply("ok"), coordinationReply("ok"))

		prepared, err := owner.Runtime().(SessionViewPreparer).PrepareSessionView(ctx, rootID)
		require.NoError(t, err)
		committed, err := prepared.Commit(ctx)
		require.NoError(t, err)

		assert.Equal(t, []string{embeddedID}, store.recursiveReads, "only the synchronous embedded subsession should be hydrated")
		assert.Equal(t, []string{rootID}, store.ownHistoryReads, "async child must not be eagerly loaded")
		assertEmbeddedHydrated(t, committed.Info.Session, embeddedID, asyncID)
	})

	t.Run("cold child restore then lazy root hydration", func(t *testing.T) {
		store, rootID, embeddedID, asyncID := buildStore(t)
		_, owner := coordinationRuntime(t, store, coordinationReply("ok"), coordinationReply("ok"))

		prepared, err := owner.Runtime().(SessionViewPreparer).PrepareSessionView(ctx, asyncID)
		require.NoError(t, err)
		_, err = prepared.Commit(ctx)
		require.NoError(t, err)
		assert.Empty(t, store.recursiveReads, "cold child restore must not hydrate root or embedded subsessions eagerly")

		rootHandle, err := owner.Runtime().SessionByID(rootID)
		require.NoError(t, err)
		rootSnap, err := rootHandle.Snapshot(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{embeddedID}, store.recursiveReads, "lazy root ensureHistory must hydrate synchronous embedded subsession")
		assertEmbeddedHydrated(t, rootSnap, embeddedID, asyncID)
	})
}
