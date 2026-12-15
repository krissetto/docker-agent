package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/subagent"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

// subagentManager supervises async subagents above the per-session driver
// layer. It owns tree metadata, parent/child linkage, latest results, and
// reporting; each child session's run/wake/delivery lifecycle is owned by its
// sessionDriver.
type subagentManager struct {
	r      *LocalRuntime
	tree   *subagent.Tree
	ctx    context.Context //nolint:containedctx // long-lived context bounding detached child sessions; cancelled by Close.
	cancel context.CancelFunc
	wg     *driverWorkGroup

	mu                sync.Mutex
	metricsMu         sync.Mutex
	processCountMu    sync.Mutex
	persistMu         sync.Mutex
	persist           *subagentPersistence
	coord             session.CoordinationStore
	closed            bool
	stopping          map[string]bool
	stoppedRoots      map[string]bool
	stoppedAdmissions map[string]bool
	stopFence         atomic.Pointer[map[string]bool]
	pendingStops      map[subagent.NodeID][]session.ChildCommit
	sessions          map[string]*sessionSubagents
	children          map[subagent.NodeID]*childRecord
	sessionToNode     map[string]subagent.NodeID
	childrenByParent  map[string]map[subagent.NodeID]*childRecord

	transitionMu sync.Mutex
	transitions  map[string]*lifecycleTransition
	admissions   map[string]session.ChildRecord
}

// sessionSubagents tracks the outstanding subagents of one session and the tree
// node that represents it (so subagents it spawns are linked under the right
// parent at any depth). For top-level sessions (synthetic root node) the session
// object is retained so tree snapshots can be mirrored onto it for persistence.
type sessionSubagents struct {
	node     subagent.NodeID
	topLevel bool
	sess     *session.Session
	unwatch  func()
	driver   weak.Pointer[sessionDriver]
}

// childRecord retains what read_subagent / send_message / reporting need about
// a subagent. The sessionDriver owns run/wake/cancel state; unwatch releases
// the manager's completion callback when the child is stopped.
type childRecord struct {
	synchronous     bool
	name            string
	parentSession   string
	parentAgentName string
	sessionID       string
	session         *session.Session
	parentSess      *session.Session
	agent           *agent.Agent
	unwatch         func()

	durable session.ChildRecord
}

// childRead is an ephemeral read projection, never retained by the manager.
type childRead struct {
	childRecord

	state  subagent.NodeState
	result string
	errMsg string
}

func newSubagentManager(r *LocalRuntime) *subagentManager {
	ctx, cancel := context.WithCancel(r.ctx())
	return &subagentManager{
		wg:       newDriverWorkGroup(),
		r:        r,
		tree:     subagent.NewTree(),
		ctx:      ctx,
		cancel:   cancel,
		sessions:         map[string]*sessionSubagents{},
		children:         map[subagent.NodeID]*childRecord{},
		sessionToNode:    map[string]subagent.NodeID{},
		childrenByParent: map[string]map[subagent.NodeID]*childRecord{},
	}
}

type lifecycleTransition struct{ token chan struct{} }

func (t *lifecycleTransition) LockContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case t.token <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (t *lifecycleTransition) Lock()   { t.token <- struct{}{} }
func (t *lifecycleTransition) Unlock() { <-t.token }

func (m *subagentManager) transition(root string) *lifecycleTransition {
	m.transitionMu.Lock()
	defer m.transitionMu.Unlock()
	if m.transitions == nil {
		m.transitions = make(map[string]*lifecycleTransition)
	}
	lock := m.transitions[root]
	if lock == nil {
		lock = &lifecycleTransition{token: make(chan struct{}, 1)}
		m.transitions[root] = lock
	}
	return lock
}

func (m *subagentManager) persistence() *subagentPersistence {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	m.persistMu.Lock()
	defer m.persistMu.Unlock()
	if m.persist == nil {
		m.persist = newSubagentPersistence(m.r.subagentStore, m.r.sessionStore)
	}
	return m.persist
}

func (m *subagentManager) updateSessionMetrics(sess *session.Session, toolCalls int64) {
	if sess == nil {
		return
	}
	input, output := sess.Usage()
	cost := sess.OwnCost()
	m.mu.Lock()
	tracked := m.sessions[sess.ID]
	var id subagent.NodeID
	if tracked != nil {
		id = tracked.node
	}
	m.mu.Unlock()
	if id == "" {
		m.ensureRoot(sess, sess.AgentName)
		id = subagent.SessionRootID(sess.ID)
	}
	// Serialize the metric mutation with snapshot capture/enqueue. Otherwise an
	// older concurrent root snapshot can be persisted after a newer one.
	m.metricsMu.Lock()
	defer m.metricsMu.Unlock()
	_, _ = m.tree.UpdateIfChanged(id, func(node *subagent.Node) {
		// Concurrent turns can finish metric snapshots out of order. Cumulative
		// counters never regress; toolCalls is the delta for this completion.
		node.Cost = max(node.Cost, cost)
		node.InputTokens = max(node.InputTokens, input)
		node.OutputTokens = max(node.OutputTokens, output)
		node.ToolCalls += toolCalls
	})
	m.persistSnapshotLocked(true)
}

func (m *subagentManager) Tree() *subagent.Tree { return m.tree }

// ensureSessionLocked returns (creating if needed) the tracking record for a
// session. node is the tree node representing the session; when empty (a
// top-level session) a synthetic root node is created. Caller holds m.mu.
func (m *subagentManager) ensureSessionLocked(sess *session.Session, agentName string, node subagent.NodeID) *sessionSubagents {
	if st, ok := m.sessions[sess.ID]; ok {
		if st.topLevel && m.r.sessionDrivers != nil && !m.closed {
			if driver, ok := m.r.sessionDrivers.Lookup(sess.ID); ok {
				m.bindRootDriverLocked(sess.ID, st, driver)
			}
		}
		return st
	}
	st := &sessionSubagents{node: node}
	if node == "" {
		st.node = subagent.SessionRootID(sess.ID)
		st.topLevel = true
		st.sess = sess

		state := subagent.NodeRunning
		if m.r.sessionDrivers != nil {
			if driver, ok := m.r.sessionDrivers.Lookup(sess.ID); ok && driver.Status().State != SessionStateRunning {
				state = subagent.NodeIdle
			}
		}
		_ = m.tree.Add(subagent.Node{ID: st.node, Agent: agentName, State: state})
		if m.r.sessionDrivers != nil && !m.closed {
			if driver, ok := m.r.sessionDrivers.Lookup(sess.ID); ok {
				m.bindRootDriverLocked(sess.ID, st, driver)
			}
		}
	}
	m.sessions[sess.ID] = st
	return st
}

// bindPublishedRootDriver reconnects an already tracked root to a published
// driver without making mere session creation a topology mutation. Registry
// callers must release their lock before calling this, and bind before waking
// accepted input so restored roots observe the first resumed turn.
func (m *subagentManager) bindPublishedRootDriver(driver *sessionDriver) {
	if driver == nil || driver.identityParent != "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if tracked := m.sessions[driver.identityID]; tracked != nil && tracked.topLevel {
		m.bindRootDriverLocked(driver.identityID, tracked, driver)
	}
}

// bindRootDriverLocked binds projection callbacks to one driver generation,
// independently of topology registration. Caller holds m.mu. Weak references
// let idle registry eviction reclaim the driver and its transcript.
func (m *subagentManager) bindRootDriverLocked(sessionID string, st *sessionSubagents, driver *sessionDriver) {
	ref := weak.Make(driver)
	if m.closed || !st.topLevel || st.driver == ref {
		return
	}
	if st.unwatch != nil {
		st.unwatch()
	}
	st.sess = nil
	st.driver = ref
	unwatchStarted := driver.OnStarted(func() {
		m.updateRootLifecycle(sessionID, ref, subagent.NodeRunning, "")
	})
	unwatchSettled := driver.OnSettled(func() {
		current := ref.Value()
		if current == nil {
			return
		}
		if lastErr := current.settledFailureError(); lastErr != "" {
			m.updateRootLifecycle(sessionID, ref, subagent.NodeFailed, lastErr)
			return
		}
		m.updateRootLifecycle(sessionID, ref, subagent.NodeIdle, "")
	})
	st.unwatch = func() { unwatchStarted(); unwatchSettled() }
}

// persistSnapshot mirrors dirty subtrees onto live session owners and stores
// each top-level root's swarm without leaking unrelated session trees.
func (m *subagentManager) persistSnapshot() {
	m.persistSnapshotLocked(false)
}

func (m *subagentManager) persistSnapshotLocked(alreadyLocked bool) {
	if !alreadyLocked {
		m.metricsMu.Lock()
		defer m.metricsMu.Unlock()
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	type projection struct {
		id   string
		sess *session.Session
		snap subagent.Snapshot
	}
	var projections []projection
	for _, snap := range m.tree.TakeDirtySnapshots() {
		id, ok := strings.CutPrefix(string(snap.Root), "root:")
		if !ok {
			continue
		}
		tracked := m.sessions[id]
		if tracked == nil || !tracked.topLevel {
			continue
		}
		snap.Durability = m.r.sessionDurability()
		projections = append(projections, projection{id, tracked.sess, snap})
	}
	m.mu.Unlock()
	for _, item := range projections {
		if m.r.sessionDrivers != nil {
			for _, id := range subtreeSessionIDs(item.snap.Nodes[0]) {
				d, ok := m.r.sessionDrivers.Lookup(id)
				if !ok {
					continue
				}
				node, _ := subtreeForSession(item.snap, id)
				tree := subagent.Snapshot{Version: item.snap.Version, Durability: item.snap.Durability, Root: node.Node.ID, Nodes: []subagent.NodeSnapshot{node}}
				d.enqueueTreeProjection(tree)
				if id == item.id {
					item.sess = nil
				}
			}
		}
		if item.sess != nil {
			item.sess.SetSubagentTree(&item.snap)
		}
		persisted := item.snap
		persisted.Nodes = clearBackgroundProcessCounts(persisted.Nodes)
		if _, ok := m.r.subagentStore.(*subagent.InMemoryStore); ok {
			_ = m.r.subagentStore.SaveTree(context.WithoutCancel(m.ctx), item.id, persisted)
		} else if persist := m.persistence(); persist != nil {
			persist.enqueueTree(item.id, persisted)
		}
	}
}

func clearBackgroundProcessCounts(nodes []subagent.NodeSnapshot) []subagent.NodeSnapshot {
	out := make([]subagent.NodeSnapshot, len(nodes))
	for i, node := range nodes {
		out[i] = node
		out[i].Node.BackgroundProcesses = 0
		out[i].Children = clearBackgroundProcessCounts(node.Children)
	}
	return out
}

func snapshotForRoot(full subagent.Snapshot, rootID subagent.NodeID) (subagent.Snapshot, bool) {
	for _, root := range full.Nodes {
		if root.Node.ID == rootID {
			return subagent.Snapshot{Version: subagent.SnapshotVersion, Durability: full.Durability, Root: rootID, Nodes: []subagent.NodeSnapshot{root}}, true
		}
	}
	return subagent.Snapshot{}, false
}

func (m *subagentManager) ensureRoot(sess *session.Session, agentName string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureSessionLocked(sess, agentName, "")
}

func (m *subagentManager) updateRootLifecycle(sessionID string, driver weak.Pointer[sessionDriver], state subagent.NodeState, errMsg string) {
	m.mu.Lock()
	tracked := m.sessions[sessionID]
	if tracked == nil || !tracked.topLevel || tracked.driver != driver || m.closed {
		m.mu.Unlock()
		return
	}
	nodeID := tracked.node
	_ = m.tree.Update(nodeID, func(node *subagent.Node) {
		node.State = state
		node.Error = errMsg
		node.NeedsAttention = state == subagent.NodeFailed
		if state == subagent.NodeFailed {
			node.WaitingOn, node.AttentionID = "failed", ""
			if current := driver.Value(); current != nil {
				current.mu.Lock()
				if count := len(current.completedTurns); count > 0 {
					node.AttentionID = subagent.AttentionIdentity("failure:" + current.completedTurns[count-1])
				}
				current.mu.Unlock()
			}
		} else {
			node.WaitingOn, node.AttentionID = "", ""
		}
	})
	m.mu.Unlock()
	m.persistSnapshot()
}

func (m *subagentManager) registerIdleChild(parent *session.Session, parentAgent string, child *session.Session, target *agent.Agent, ref subagent.AllowedSubagent) error {
	_, err := m.admitChild(parent, parentAgent, child, target, ref, "", false)
	return err
}

func (m *subagentManager) Spawn(parent *session.Session, parentAgent string, ref subagent.AllowedSubagent, task string) (subagent.NodeID, error) {
	return m.spawnContext(m.ctx, parent, parentAgent, ref, task)
}

func (m *subagentManager) spawnContext(ctx context.Context, parent *session.Session, parentAgent string, ref subagent.AllowedSubagent, task string) (subagent.NodeID, error) {
	if !m.r.sessionDelegationEnabled(parent) {
		return "", errSubagentsDisabled
	}
	m.mu.Lock()
	err := m.spawnAdmissionErrorLocked(parent)
	m.mu.Unlock()
	if err != nil {
		return "", err
	}
	currentTeam := m.r.teamForContext(ctx, parent)
	if currentTeam == nil {
		return "", errors.New("parent session has no captured team environment")
	}
	target, err := currentTeam.Agent(ref.Agent)
	if err != nil {
		return "", err
	}
	approved, policy, permissions := parent.SafetySettings()
	child := newSubSession(parent, SubSessionConfig{AgentName: ref.Agent, ToolsApproved: approved, SafetyPolicy: policy, Permissions: permissions, NonInteractive: true, PinAgent: true}, target)
	child.AsyncSubagent = true
	child.DelegationLineage = append(parent.DelegationLineageSnapshot(), parentAgent)
	turnID, err := newSessionRequestID()
	if err != nil {
		return "", err
	}
	input := session.UserMessage(task)
	input.Pending, input.Accepted, input.TurnID = true, true, turnID
	input.InputOrigin, input.SenderID, input.SenderName, input.InputMode = session.InputOriginAgent, parent.ID, parentAgent, "turn"
	child.AddMessage(input)
	// Admission checks above have passed; pin the child's own recall for its
	// own scope before admission persists it. The queued task is never part of it.
	m.r.captureInitialRecallPinForAgent(ctx, child, target)
	id, err := m.admitChildContextForTeam(ctx, parent, parentAgent, child, target, ref, task, true, currentTeam)
	if err != nil {
		return "", err
	}
	// Admission queued a tree view with the child idle. Each owner keeps only its
	// newest view, so publish this one before the child can start: otherwise the
	// running view can replace it and observers never see the child created idle.
	if err := m.applyTreeProjections(ctx, parent.ID); err != nil {
		slog.DebugContext(ctx, "Publishing the admitted child's tree view failed", "session_id", child.ID, "error", err)
	}
	if d, ok := m.r.sessionDrivers.Lookup(child.ID); ok {
		d.WakePending()
	}
	return id, nil
}

func (m *subagentManager) admitChild(parent *session.Session, parentAgent string, child *session.Session, target *agent.Agent, ref subagent.AllowedSubagent, task string, autonomous bool) (subagent.NodeID, error) {
	return m.admitChildContext(m.ctx, parent, parentAgent, child, target, ref, task, autonomous)
}

func (m *subagentManager) admitChildContext(ctx context.Context, parent *session.Session, parentAgent string, child *session.Session, target *agent.Agent, ref subagent.AllowedSubagent, task string, autonomous bool) (subagent.NodeID, error) {
	return m.admitChildContextForTeam(ctx, parent, parentAgent, child, target, ref, task, autonomous, m.r.teamForContext(ctx, parent))
}

// admitChildContextForTeam admits one child within the shared admission budget.
// Ownership per pass (see admitChildAttempt): the root transition lock is held only
// inside an attempt and is released before any capacity wait. The environment lease,
// the 2s operation deadline, and the budget are shared by all passes.
// The caller's parentAgent is not used: each attempt resolves the parent's agent from the
// grantor, so the value is intentionally blank here.
func (m *subagentManager) admitChildContextForTeam(ctx context.Context, parent *session.Session, _ string, child *session.Session, target *agent.Agent, ref subagent.AllowedSubagent, task string, autonomous bool, tm *team.Team) (subagent.NodeID, error) {
	opCtx, releaseEnvironment, err := m.r.captureEnvironmentForOperation(ctx, parent)
	if err != nil {
		return "", err
	}
	defer releaseEnvironment()
	ctx = opCtx
	if captured := m.r.teamForContext(ctx, parent); captured != nil {
		tm = captured
	}
	if tm == nil {
		return "", errors.New("parent session has no captured team environment")
	}
	ctx, cancel := context.WithTimeout(ctx, defaultSubagentPersistenceTimeout)
	defer cancel()
	var id subagent.NodeID
	err = m.r.sessionDrivers.retryCapacityBusy(ctx, func() error {
		var attemptErr error
		id, attemptErr = m.admitChildAttempt(ctx, parent, child, target, ref, task, autonomous, tm)
		return attemptErr
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// admitChildAttempt is one admission pass. It holds the root transition lock from
// its first line until it returns, and waits on nothing. A busy oldest driver
// surfaces only at PrepareRestore, before any admission state or durable child
// write, so the caller releases the transition lock, waits, and reruns this pass
// from the top. Rerun safety: the parent row write tolerates ErrAlreadyExists,
// attribute stamping is idempotent, and the reservation is rebuilt on each pass.
func (m *subagentManager) admitChildAttempt(ctx context.Context, parent, child *session.Session, target *agent.Agent, ref subagent.AllowedSubagent, task string, autonomous bool, tm *team.Team) (subagent.NodeID, error) {
	transition := m.transition(m.rootSessionLockedSafe(parent.ID))
	if err := transition.LockContext(ctx); err != nil {
		return "", err
	}
	defer transition.Unlock()
	if autonomous && !m.r.acceptSessionDelegation(parent) {
		return "", errSubagentsDisabled
	}
	grantor := m.r.resolveSessionAgentContext(ctx, parent)
	if grantor == nil {
		return "", &SessionError{Kind: SessionErrorNotFound, SessionID: parent.ID, Operation: "resolve_parent_agent"}
	}
	parentAgent := grantor.Name()
	if m.r.sessionStore != nil {
		if _, err := session.ReadSessionMetadata(ctx, m.r.sessionStore, parent.ID); errors.Is(err, session.ErrNotFound) {
			if bound, _ := parent.Attribute(SessionAgentAttribute); bound == "" {
				parent.SetAttribute(SessionAgentAttribute, parentAgent)
				parent.SetAttribute(SessionAgentIDAttribute, configuredAgentID(tm, parentAgent))
			}
			if err := m.r.sessionStore.AddSession(ctx, parent.OwnSnapshot()); err != nil && !errors.Is(err, session.ErrAlreadyExists) {
				return "", err
			}
		} else if err != nil {
			return "", err
		}
	}
	child.SetAttribute(SessionAgentAttribute, ref.Agent)
	child.SetAttribute(SessionAgentIDAttribute, configuredAgentID(tm, ref.Agent))
	child.AgentID = configuredAgentID(tm, ref.Agent)
	child.SetAttribute(SessionParentAgentAttribute, parentAgent)
	child.SetAttribute(SessionParentAgentIDAttribute, configuredAgentID(tm, parentAgent))
	reservation, err := m.r.sessionDrivers.PrepareRestore(ctx, child)
	if err != nil {
		return "", err
	}
	defer reservation.Discard()
	if task != "" || autonomous {
		if err := m.r.sessionDrivers.admitRun(reservation.driver); err != nil {
			return "", err
		}
	}
	m.mu.Lock()
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return "", err
	}
	if err := m.spawnAdmissionErrorLocked(parent); err != nil {
		m.mu.Unlock()
		return "", err
	}
	tracked := m.ensureSessionLocked(parent, parentAgent, "")
	id := m.tree.NewNodeID()
	node := subagent.Node{ID: id, Parent: tracked.node, SessionID: child.ID, Agent: ref.Agent, Name: ref.Name, Description: ref.Description, State: subagent.NodeIdle, CreatedAt: time.Now()}
	node.Task, _ = subagent.PreviewText(task, subagent.PreviewLen)
	record := session.ChildRecord{RootSessionID: m.rootSessionLocked(parent.ID), ParentSessionID: parent.ID, Node: node, Revision: 1}
	rec := &childRecord{name: ref.DisplayName(), parentSession: parent.ID, parentAgentName: parentAgent, sessionID: child.ID, agent: target, durable: record}
	if _, resident := m.r.sessionDrivers.Lookup(parent.ID); !resident {
		rec.parentSess = parent.Clone()
	}
	d := reservation.driver
	d.SetPreStartErrorGate(func() error { return m.admitChildRun(id) }, nil)
	rec.unwatch = d.OnStarted(func() { m.markChildRunning(id) })
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		rec.unwatch()
		return "", err
	}
	if m.admissions == nil {
		m.admissions = make(map[string]session.ChildRecord)
	}
	m.admissions[child.ID] = record
	m.publishStopFenceLocked()
	m.mu.Unlock()
	err = m.admitDurableChild(parent, child, record)
	if err != nil {
		rec.unwatch()
		return "", err
	}
	if m.r.sessionStore != nil {
		if err := recordTeamRevision(ctx, m.r.sessionStore, tm, child, ref.Agent); err != nil {
			rec.unwatch()
			return "", err
		}
	}
	m.mu.Lock()
	fenced := !m.parentAcceptsSpawnLocked(parent.ID)
	if fenced {
		m.mu.Unlock()
		stopped := record
		stopped.Node.State = subagent.NodeStopped
		if err := m.commitChildren(m.ctx, []session.ChildCommit{{ExpectedRevision: record.Revision, Record: stopped}}); err != nil {
			rec.unwatch()
			return "", err
		}
		m.mu.Lock()
		delete(m.admissions, child.ID)
		if m.stoppedAdmissions == nil {
			m.stoppedAdmissions = make(map[string]bool)
		}
		m.stoppedAdmissions[child.ID] = true
		m.publishStopFenceLocked()
		m.mu.Unlock()
		rec.unwatch()
		return "", &SessionError{Kind: SessionErrorStopped, SessionID: child.ID, Operation: "admit_child"}
	}
	delete(m.admissions, child.ID)
	err = m.r.sessionDrivers.ActivateRestoreBatch([]*restoreDriverReservation{reservation}, func() error {
		if err := m.tree.Add(node); err != nil {
			return err
		}
		m.putChildLocked(id, rec)
		m.sessions[child.ID] = &sessionSubagents{node: id}
		return nil
	})
	// Admission and registry activation have committed. Publish once to the
	// parent's existing journal; restore/import never passes through this path.
	if err == nil {
		events := m.r.sessionEvents
		if parentDriver, ok := m.r.sessionDrivers.Lookup(parent.ID); ok {
			events = parentDriver.events
		}
		events.Publish(parent.ID, &SubagentCreatedEvent{
			AgentContext: newAgentContext(parentAgent),
			Type:         "subagent_created", SessionID: parent.ID, ParentSessionID: parent.ID,
			ChildSessionID: child.ID, NodeID: id, CreatedAt: node.CreatedAt,
		})
	}
	if err == nil && task != "" && m.r.TitleGenerator(m.ctx) != nil {
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			m.startChildTitle(child, task)
		}()
	}
	m.mu.Unlock()
	if err != nil {
		rec.unwatch()
		return "", err
	}
	m.persistSnapshot()

	return id, nil
}

type childAdmissionDenial string

const (
	childAdmissionParentStopped childAdmissionDenial = "parent_stopped"
	childAdmissionDepth         childAdmissionDenial = "depth"
	childAdmissionMissing       childAdmissionDenial = "missing"
	childAdmissionStopped       childAdmissionDenial = "stopped"
)

type childAdmissionRequest struct {
	parentSession string
	childID       subagent.NodeID
	spawn         bool
}

type childAdmissionDecision struct {
	denial        childAdmissionDenial
	parentSession string
	limit         int
}

func (m *subagentManager) childAdmissionLocked(request childAdmissionRequest) childAdmissionDecision {
	parentSession := request.parentSession
	if request.spawn {
		if parentSession == "" || !m.parentAcceptsSpawnLocked(parentSession) {
			return childAdmissionDecision{denial: childAdmissionParentStopped, parentSession: parentSession}
		}
	} else {
		rec := m.children[request.childID]
		if rec == nil {
			return childAdmissionDecision{denial: childAdmissionMissing}
		}
		parentSession = rec.parentSession
		if rec.durable.Node.State == subagent.NodeStopped || m.closed || m.sessionStoppingLocked(rec.sessionID) || !m.parentAcceptsSpawnLocked(rec.durable.RootSessionID) {
			return childAdmissionDecision{denial: childAdmissionStopped, parentSession: parentSession}
		}
	}

	if request.spawn && !limitAllows(m.sessionDepthLocked(parentSession), m.r.maxSubagentDepth) {
		return childAdmissionDecision{denial: childAdmissionDepth, parentSession: parentSession, limit: m.r.maxSubagentDepth}
	}
	return childAdmissionDecision{parentSession: parentSession}
}

func (m *subagentManager) childAdmissionError(request childAdmissionRequest, decision childAdmissionDecision) error {
	switch decision.denial {
	case "":
		return nil
	case childAdmissionParentStopped:
		return errors.New("parent session is stopped")
	case childAdmissionDepth:
		return &SessionError{Kind: SessionErrorCapacity, SessionID: decision.parentSession, Operation: "subagent_depth", Limit: decision.limit}
	case childAdmissionMissing:
		return &SessionError{Kind: SessionErrorNotFound, Operation: "admit_child_run"}
	case childAdmissionStopped:
		sessionID := ""
		if rec := m.children[request.childID]; rec != nil {
			sessionID = rec.sessionID
		}
		return &SessionError{Kind: SessionErrorStopped, SessionID: sessionID, Operation: "admit_child_run"}
	default:
		return &SessionError{Kind: SessionErrorInvalid, Operation: "subagent_admission"}
	}
}

func (m *subagentManager) spawnAdmissionErrorLocked(parentSess *session.Session) error {
	parentSession := ""
	if parentSess != nil {
		parentSession = parentSess.ID
	}
	request := childAdmissionRequest{parentSession: parentSession, spawn: true}
	return m.childAdmissionError(request, m.childAdmissionLocked(request))
}

func activeSubagentState(state subagent.NodeState) bool {
	return state == subagent.NodeStarting || state == subagent.NodeRunning
}

// admitChildRun atomically reserves capacity by moving a quiescent session to
// Starting. Starting -> Running does not consume a second slot.
func (m *subagentManager) admitChildRun(childID subagent.NodeID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	request := childAdmissionRequest{childID: childID}
	return m.childAdmissionError(request, m.childAdmissionLocked(request))
}

func (m *subagentManager) abortChildStart(subagent.NodeID) { m.signalCapacityRelease() }

// signalCapacityRelease coalesces admission opportunities. The worker is
// started lazily so focused tests that build a manager literal get the same
// lifecycle behavior as production constructors.
func (m *subagentManager) signalCapacityRelease() { m.r.sessionDrivers.signalWork() }

func (m *subagentManager) rootSessionLockedSafe(sessionID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rootSessionLocked(sessionID)
}

// putChildLocked inserts or replaces a child record while keeping sessionToNode
// and childrenByParent indexes strictly consistent. Caller holds m.mu.
func (m *subagentManager) putChildLocked(id subagent.NodeID, rec *childRecord) {
	if old := m.children[id]; old != nil {
		if old.sessionID != "" && m.sessionToNode[old.sessionID] == id {
			delete(m.sessionToNode, old.sessionID)
		}
		if byParent := m.childrenByParent[old.parentSession]; byParent != nil {
			delete(byParent, id)
			if len(byParent) == 0 {
				delete(m.childrenByParent, old.parentSession)
			}
		}
	}
	if m.children == nil {
		m.children = make(map[subagent.NodeID]*childRecord)
	}
	m.children[id] = rec
	if rec == nil {
		return
	}
	if rec.sessionID != "" {
		if m.sessionToNode == nil {
			m.sessionToNode = make(map[string]subagent.NodeID)
		}
		m.sessionToNode[rec.sessionID] = id
	}
	if m.childrenByParent == nil {
		m.childrenByParent = make(map[string]map[subagent.NodeID]*childRecord)
	}
	byParent := m.childrenByParent[rec.parentSession]
	if byParent == nil {
		byParent = make(map[subagent.NodeID]*childRecord)
		m.childrenByParent[rec.parentSession] = byParent
	}
	byParent[id] = rec
}

// deleteChildLocked removes a child record and cleans up its indexes. Caller holds m.mu.
func (m *subagentManager) deleteChildLocked(id subagent.NodeID) {
	old := m.children[id]
	if old == nil {
		return
	}
	delete(m.children, id)
	if old.sessionID != "" && m.sessionToNode[old.sessionID] == id {
		delete(m.sessionToNode, old.sessionID)
	}
	if byParent := m.childrenByParent[old.parentSession]; byParent != nil {
		delete(byParent, id)
		if len(byParent) == 0 {
			delete(m.childrenByParent, old.parentSession)
		}
	}
}

// lookupNodeBySessionLocked resolves a child session ID in O(1) via
// sessionToNode, falling back to a scan only if m.children was mutated directly
// outside putChildLocked (e.g. in white-box tests). Caller holds m.mu.
// forEachDirectChildLocked iterates direct children of parentSessionID in
// O(direct children) via childrenByParent, falling back to a scan only if
// m.children was mutated directly outside putChildLocked (e.g. in white-box tests).
// Caller holds m.mu.
func (m *subagentManager) forEachDirectChildLocked(parentSessionID string, fn func(subagent.NodeID, *childRecord) bool) {
	if len(m.sessionToNode) == len(m.children) {
		for id, rec := range m.childrenByParent[parentSessionID] {
			if !fn(id, rec) {
				return
			}
		}
		return
	}
	for id, rec := range m.children {
		if rec != nil && rec.parentSession == parentSessionID {
			if !fn(id, rec) {
				return
			}
		}
	}
}

func (m *subagentManager) lookupNodeBySessionLocked(sessionID string) (subagent.NodeID, *childRecord, bool) {
	if id, ok := m.sessionToNode[sessionID]; ok {
		if rec := m.children[id]; rec != nil && rec.sessionID == sessionID {
			return id, rec, true
		}
	}
	if len(m.sessionToNode) == len(m.children) {
		return "", nil, false
	}
	for id, rec := range m.children {
		if rec != nil && rec.sessionID == sessionID {
			return id, rec, true
		}
	}
	return "", nil, false
}

func (m *subagentManager) rootSessionLocked(sessionID string) string {
	seen := map[string]bool{}
	for sessionID != "" && !seen[sessionID] {
		seen[sessionID] = true
		_, rec, ok := m.lookupNodeBySessionLocked(sessionID)
		if !ok || rec.parentSession == "" {
			return sessionID
		}
		sessionID = rec.parentSession
	}
	return sessionID
}

func (m *subagentManager) sessionDepthLocked(sessionID string) int {
	depth := 0
	seen := map[string]bool{}
	for sessionID != "" && !seen[sessionID] {
		seen[sessionID] = true
		_, rec, ok := m.lookupNodeBySessionLocked(sessionID)
		if !ok || rec.parentSession == "" {
			return depth
		}
		depth++
		sessionID = rec.parentSession
	}
	return depth
}

// sessionAdmissionError is lock-free: actor admission may hold driver.mu.
func (m *subagentManager) sessionAdmissionError(sessionID string) error {
	if fence := m.stopFence.Load(); fence != nil && (*fence)[sessionID] {
		return &SessionError{Kind: SessionErrorStopped, SessionID: sessionID, Operation: "stop_subtree", Detail: "subtree stop is awaiting authoritative acknowledgement"}
	}
	return nil
}

func (m *subagentManager) publishStopFenceLocked() {
	fence := make(map[string]bool, len(m.stopping))
	maps.Copy(fence, m.stopping)
	maps.Copy(fence, m.stoppedRoots)
	maps.Copy(fence, m.stoppedAdmissions)
	for _, rec := range m.children {
		if m.stoppedRoots[rec.durable.RootSessionID] {
			fence[rec.sessionID] = true
		}
	}
	for id, rec := range m.admissions {
		if m.stoppedRoots[rec.RootSessionID] {
			fence[id] = true
		}
	}
	m.stopFence.Store(&fence)
}

func (m *subagentManager) sessionStoppingLocked(sessionID string) bool {
	seen := map[string]bool{}
	for sessionID != "" && !seen[sessionID] {
		if m.stopping[sessionID] {
			return true
		}
		seen[sessionID] = true
		parent := ""
		for _, rec := range m.children {
			if rec.sessionID == sessionID {
				parent = rec.parentSession
				break
			}
		}
		sessionID = parent
	}
	return false
}

func (m *subagentManager) parentAcceptsSpawnLocked(sessionID string) bool {
	if m.closed || m.sessionStoppingLocked(sessionID) {
		return false
	}
	if m.r.sessionDrivers != nil {
		m.r.sessionDrivers.mu.Lock()
		_, deleted := m.r.sessionDrivers.deleted[sessionID]
		_, stopped := m.r.sessionDrivers.stoppedTrees[sessionID]
		m.r.sessionDrivers.mu.Unlock()
		if deleted || stopped {
			return false
		}
	}
	for _, rec := range m.children {
		if rec.sessionID == sessionID {
			return rec.durable.Node.State != subagent.NodeStopped
		}
	}
	return true
}

// startChildTitle titles a freshly spawned subagent session from its first
// user message, exactly like a root session's first prompt. The caller runs it
// in manager-owned lifecycle work. Best-effort: failures never affect the run.
func (m *subagentManager) startChildTitle(childSess *session.Session, task string) {
	gen := m.r.TitleGenerator(m.ctx)
	if gen == nil {
		return
	}
	title, err := gen.Generate(m.ctx, childSess.ID, []string{task})
	if err != nil || title == "" {
		slog.DebugContext(m.ctx, "Subagent title generation skipped", "session_id", childSess.ID, "error", err)
		return
	}
	// The store row may not exist yet (the child persists after its first
	// turn); UpdateSessionTitle still sets the in-memory title, which the
	// first persist then writes.
	if err := m.r.UpdateSessionTitle(m.ctx, childSess, title); err != nil {
		slog.DebugContext(m.ctx, "Subagent title not yet persistable", "session_id", childSess.ID, "error", err)
	}
}

// markChildRunning records that a child driver's turn has started. This keeps
// the swarm tree/TUI in sync when a previously-idle subagent is woken by a
// descendant report or other detached input.
func (m *subagentManager) updateBackgroundProcessCount(driver *sessionDriver) {
	if m == nil || driver == nil {
		return
	}
	m.processCountMu.Lock()
	defer m.processCountMu.Unlock()
	driver.mu.Lock()
	count := 0
	for _, process := range driver.backgroundProcesses {
		if process.State == tools.BackgroundProcessRunning {
			count++
		}
	}
	sessionID := driver.sessionIDLocked()
	driver.mu.Unlock()
	if sessionID == "" {
		return
	}
	m.mu.Lock()
	tracked := m.sessions[sessionID]
	if tracked == nil || tracked.topLevel || tracked.node == "" || m.closed {
		m.mu.Unlock()
		return
	}
	nodeID := tracked.node
	rec := m.children[nodeID]
	if rec == nil || rec.sessionID != sessionID {
		m.mu.Unlock()
		return
	}
	if rec.durable.Node.State == subagent.NodeStopped || m.sessionStoppingLocked(sessionID) {
		// A stop fence clears the ephemeral projection even when process callbacks race stop.
		count = 0
	}
	m.mu.Unlock()
	changed, err := m.tree.UpdateIfChanged(nodeID, func(node *subagent.Node) {
		if node.SessionID == sessionID {
			node.BackgroundProcesses = count
		}
	})
	if err == nil && changed {
		m.persistSnapshot()
	}
}

func (m *subagentManager) markChildRunning(childID subagent.NodeID) {
	m.mu.Lock()
	rec := m.children[childID]
	if rec == nil || rec.durable.Node.State == subagent.NodeStopped {
		m.mu.Unlock()
		return
	}
	_ = m.tree.Update(childID, func(n *subagent.Node) {
		n.State = subagent.NodeRunning
		// The previous run's failure no longer describes a live turn.
		n.Error = ""
		if n.WaitingOn == "failed" {
			n.WaitingOn, n.NeedsAttention, n.AttentionID = "", false, ""
		}
	})
	m.mu.Unlock()
	m.persistSnapshot()
}

// stopChild explicitly finalizes a subagent of parentID: it cancels any
// in-flight run, releases callbacks, and stops its own subagents recursively.
// Stopped subagents keep their record so read_subagent still works, but accept
// no future input.
func (m *subagentManager) stopChild(parentID string, id subagent.NodeID) (string, error) {
	return m.stopChildAuthorized(m.ctx, parentID, id, true)
}

func (m *subagentManager) stopChildContext(ctx context.Context, parentID string, id subagent.NodeID) (string, error) {
	return m.stopChildAuthorized(ctx, parentID, id, false)
}

func (m *subagentManager) stopChildAuthorized(ctx context.Context, parentID string, id subagent.NodeID, directChild bool) (string, error) {
	// The manager gate serializes child admission with the canonical stop.
	// Starting drivers recheck that gate after reserving capacity, so durable
	// I/O must not hold the registry-wide run admission mutex.
	transition := m.transition(m.rootSessionLockedSafe(parentID))
	if err := transition.LockContext(ctx); err != nil {
		return "", err
	}
	m.mu.Lock()
	rec := m.children[id]
	if rec == nil || (directChild && rec.parentSession != parentID) || m.rootSessionLocked(rec.sessionID) != m.rootSessionLocked(parentID) {
		m.mu.Unlock()
		transition.Unlock()
		return "", fmt.Errorf("no owned subagent with id %q", id)
	}
	name := rec.name
	var unwatches []func()
	var stopped []*childRecord
	var collect func(*childRecord)
	collect = func(rec *childRecord) {
		stopped = append(stopped, rec)
		m.forEachDirectChildLocked(rec.sessionID, func(_ subagent.NodeID, child *childRecord) bool {
			collect(child)
			return true
		})
	}
	collect(rec)
	if _, retry := m.pendingStops[id]; !retry {
		for _, child := range stopped {
			if m.stopping[child.sessionID] {
				m.mu.Unlock()
				transition.Unlock()
				return "", &SessionError{Kind: SessionErrorPersistence, SessionID: child.sessionID, Operation: "stop_subtree", Detail: "retry the unresolved subtree stop before stopping an overlapping subtree"}
			}
		}
	}
	if m.stopping == nil {
		m.stopping = make(map[string]bool)
	}
	for _, child := range stopped {
		m.stopping[child.sessionID] = true
	}
	m.publishStopFenceLocked()
	commits := make([]session.ChildCommit, 0, len(stopped))
	for _, child := range stopped {
		if child.durable.Node.State == subagent.NodeStopped {
			// Repeated stop fences a prepared or published manual-view capability.
			g := m.r.sessionDrivers
			g.mu.Lock()
			hasView := g.reservations[child.sessionID] != nil
			if driver := g.drivers[child.sessionID]; driver != nil {
				driver.mu.Lock()
				hasView = hasView || driver.stoppedView
				driver.mu.Unlock()
			}
			g.mu.Unlock()
			if !hasView {
				continue
			}
		}
		record := child.durable
		record.Node.State, record.Node.NeedsAttention, record.Node.WaitingOn, record.Node.AttentionID = subagent.NodeStopped, false, "", ""
		commits = append(commits, session.ChildCommit{ExpectedRevision: record.Revision, Record: record})
	}
	if pending, ok := m.pendingStops[id]; ok {
		commits = pending
	}
	m.mu.Unlock()
	err := m.commitChildren(ctx, commits)
	m.mu.Lock()
	if err != nil {
		if m.pendingStops == nil {
			m.pendingStops = make(map[subagent.NodeID][]session.ChildCommit)
		}
		m.pendingStops[id] = commits
		m.mu.Unlock()
		transition.Unlock()
		return "", err
	}
	delete(m.pendingStops, id)
	for _, commit := range commits {
		record := commit.Record
		record.Revision++
		for _, child := range stopped {
			if child.sessionID == record.Node.SessionID {
				child.durable = record
			}
		}
		_ = m.tree.Update(record.Node.ID, func(n *subagent.Node) {
			n.State, n.NeedsAttention, n.WaitingOn, n.BackgroundProcesses, n.AttentionID = subagent.NodeStopped, false, "", 0, ""
		})
	}
	for _, child := range stopped {
		if child.unwatch != nil {
			unwatches = append(unwatches, child.unwatch)
			child.unwatch = nil
		}
	}
	m.mu.Unlock()
	transition.Unlock()
	// The committed tombstone closes admission before execution is retired.
	for _, unwatch := range unwatches {
		unwatch()
	}
	for _, child := range stopped {
		if d, ok := m.r.sessionDrivers.Lookup(child.sessionID); ok {
			d.requestStopWithExplicitStopped()
		}
	}
	m.mu.Lock()
	for _, child := range stopped {
		delete(m.stopping, child.sessionID)
	}
	m.publishStopFenceLocked()
	m.mu.Unlock()
	var cleanupErrs []error
	for _, child := range stopped {
		d, ok := m.r.sessionDrivers.Lookup(child.sessionID)
		if !ok {
			continue
		}
		if err := d.awaitStop(ctx); err != nil {
			return "", err
		}
		select {
		case <-d.Done():
		case <-ctx.Done():
			return "", ctx.Err()
		}
		d.evictHistoryIfPersisted()
		if m.r.sessionEvents != nil {
			m.r.sessionEvents.ClearReplay(child.sessionID)
		}
		if m.r.sessionStore != nil {
			m.mu.Lock()
			child.session = nil
			m.mu.Unlock()
		}
		d.mu.Lock()
		settling, generation, runErr := d.settling(), d.generation, d.completionRunErr
		d.mu.Unlock()
		if settling {
			d.finishRunContext(ctx, generation, runErr)
		}
		d.mu.Lock()
		err := d.completionErr
		d.mu.Unlock()
		if err != nil {
			return "", err
		}
		cleanupErrs = append(cleanupErrs, d.cleanupResources(ctx))
	}
	m.signalCapacityRelease()
	m.persistSnapshot()
	// Stop's receipt includes its own root and descendant journals, never
	// unrelated dirty owners. Each acknowledgement applies the newest view.
	descendants := make([]string, 0, len(stopped))
	for _, child := range stopped {
		descendants = append(descendants, child.sessionID)
	}
	if err := m.applyTreeProjections(ctx, parentID, descendants...); err != nil {
		return "", errors.Join(append(cleanupErrs, err)...)
	}
	return name, errors.Join(cleanupErrs...)
}

// applyTreeProjections applies the newest queued tree view on the journals of
// sessionID's root and ancestors, then on the extra sessions, and returns once
// each owner has published it. Each owner runs applyTreeProjectionLocked, a
// state-only command (swap the queued view, SetSubagentTree, Publish) that
// never spawns, admits or stops a subagent.
//
// It blocks on those owners, so it must not be called from inside an owner
// command. Its callers, spawn and stop, are tool handlers that run on a turn's
// goroutine; spawn also takes the parent driver lock on entry, so re-entering
// it from an owner command is unsupported (decided, not just untested).
func (m *subagentManager) applyTreeProjections(ctx context.Context, sessionID string, extra ...string) error {
	rootID := m.rootSessionLockedSafe(sessionID)
	ids := []string{rootID}
	m.mu.Lock()
	for current := sessionID; current != "" && current != rootID; {
		ids = append(ids, current)
		tracked := m.sessions[current]
		if tracked == nil {
			break
		}
		ancestor := m.children[tracked.node]
		if ancestor == nil {
			break
		}
		current = ancestor.parentSession
	}
	m.mu.Unlock()
	ids = append(ids, extra...)
	for _, id := range ids {
		if d, ok := m.r.sessionDrivers.Lookup(id); ok {
			if err := d.ownerCall(ctx, d.applyTreeProjectionLocked); err != nil {
				return err
			}
		}
	}
	return nil
}

// commitChildren requires atomic storage for subtree changes. An ambiguous
// acknowledgement is reconciled against every stable identity and revision.
func (m *subagentManager) commitChildren(ctx context.Context, commits []session.ChildCommit) error {
	if len(commits) == 0 {
		return nil
	}
	store, ok := m.coordination().(session.ChildCommitBatchStore)
	if !ok {
		return &SessionError{Kind: SessionErrorUnsupported, Operation: "stop_subagent"}
	}
	ctx, cancel := context.WithTimeout(ctx, defaultSubagentPersistenceTimeout)
	defer cancel()
	err := store.CommitChildren(ctx, commits)
	if err == nil {
		return nil
	}
	reconcileCtx, reconcileCancel := context.WithTimeout(ctx, defaultSubagentPersistenceTimeout)
	defer reconcileCancel()
	records, loadErr := m.coordination().LoadChildren(reconcileCtx, commits[0].Record.RootSessionID)
	if loadErr != nil {
		return err
	}
	for _, commit := range commits {
		matched := false
		for _, record := range records {
			if record.Node.ID == commit.Record.Node.ID && record.Node.SessionID == commit.Record.Node.SessionID && record.Revision == commit.ExpectedRevision+1 && record.Node.State == subagent.NodeStopped {
				matched = true
				break
			}
		}
		if !matched {
			return err
		}
	}
	return nil
}

// deliver routes input to a subagent's session driver. The manager validates
// stopped/ownership state before calling this, so a known idle child may wake.
func (m *subagentManager) deliver(sessionID, content string) bool {
	return m.deliverAgent(sessionID, content, "", "")
}

func (m *subagentManager) deliverAgent(sessionID, content, senderID, senderName string) bool {
	id, err := newSessionRequestID()
	if err != nil {
		return false
	}
	return m.r.sessionDrivers.PostKnown(m.ctx, sessionID, QueuedMessage{Content: content, RequestID: id, InputOrigin: session.InputOriginAgent, SenderID: senderID, SenderName: senderName, InputMode: "steer"}, true)
}

// deliverExplicitToParent rejects absent inboxes rather than acknowledging a
// process-local orphan buffer as delivery.
func (m *subagentManager) deliverExplicitToParent(sessionID, content string, sender ...string) bool {
	var senderID, senderName string
	if len(sender) == 2 {
		senderID, senderName = sender[0], sender[1]
	}
	id, err := newSessionRequestID()
	if err != nil {
		return false
	}
	_, err = m.postAgentCommunication(m.ctx, sessionID, agentCommunication(content, id, senderID, senderName, subagent.DeliveryGuidance))
	return err == nil
}

// systemInfo wraps a runtime-authored note so the model can distinguish
// harness/system information from ordinary conversation content.
func systemInfo(body string) string {
	return subagent.WrapSystemInfo(body)
}

// nodeForSession returns the subagent node backing a child session, if any.
func (m *subagentManager) nodeForSession(sessionID string) (subagent.NodeID, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, _, ok := m.lookupNodeBySessionLocked(sessionID)
	return id, ok
}

// ensureChildDriver lazily rebuilds an evicted persistent child's driver. The
// restore gate serializes rebinds so concurrent send/attach callers cannot
// publish duplicate driver generations.
// ensureChildDriver rebinds a stopped or idle child within the shared admission
// budget. Each pass (ensureChildDriverAttempt) holds restore:<id> only while it
// runs and releases it before any capacity wait; a busy oldest driver is never
// recorded as an unreachable child. Only the final typed denial is wrapped.
func (m *subagentManager) ensureChildDriver(ctx context.Context, id subagent.NodeID) error {
	return m.r.sessionDrivers.retryCapacityBusy(ctx, func() error { return m.ensureChildDriverAttempt(ctx, id) })
}

// ensureChildDriverAttempt is one rebind pass. It holds restore:<id> from its
// first line until it returns and waits on nothing. Rerun safety: each pass
// re-reads the child record under m.mu, re-checks Lookup (a concurrent restore
// makes this a no-op), and reloads or clones the stored session, so no state is
// carried between passes. fail() only wraps an error; it records nothing.
func (m *subagentManager) ensureChildDriverAttempt(ctx context.Context, id subagent.NodeID) error {
	restore := m.transition("restore:" + string(id))
	if err := restore.LockContext(ctx); err != nil {
		return err
	}
	defer restore.Unlock()

	m.mu.Lock()
	rec := m.children[id]
	if rec == nil {
		m.mu.Unlock()
		return fmt.Errorf("no subagent with id %q", id)
	}
	if rec.durable.Node.State == subagent.NodeStopped || m.sessionStoppingLocked(rec.sessionID) {
		m.mu.Unlock()
		return fmt.Errorf("subagent %q has been stopped; spawn a new one", id)
	}
	sessionID, parentSession := rec.sessionID, rec.parentSession
	var retained *session.Session
	if rec.session != nil {
		retained = rec.session.Clone()
	}
	m.mu.Unlock()
	fail := func(err error) error {
		return fmt.Errorf("subagent %q is unreachable: restore persistent session: %w", id, err)
	}
	if existing, ok := m.r.sessionDrivers.Lookup(sessionID); ok {
		if !existing.registrySnapshot().reclaiming {
			return nil
		}
		// A reclaiming generation must finish retiring before this child rebinds. The wait
		// happens after this pass releases the restore lock, on the same-ID budget.
		m.r.sessionDrivers.mu.Lock()
		wait, err := m.r.sessionDrivers.generationWaitLocked(sessionID, existing)
		m.r.sessionDrivers.mu.Unlock()
		if err != nil {
			return fail(err)
		}
		if wait != nil {
			return &capacityWaitError{capacity: fail(wait.capacity), busy: wait.busy, superseded: true}
		}
		return nil
	}

	var loaded *session.Session
	if retained != nil {
		loaded = retained
	} else {
		if m.r.sessionStore == nil || sessionID == "" {
			return fail(errors.New("session snapshot and store are unavailable"))
		}
		var err error
		loaded, err = readSessionOwnHistory(ctx, m.r.sessionStore, sessionID)
		if err != nil {
			return fail(err)
		}
	}
	if loaded == nil || loaded.ID != sessionID || loaded.ParentID != parentSession {
		return fail(errors.New("child session has invalid identity or parent binding"))
	}
	if retained == nil {
		// The retained snapshot is already a private clone; only store-loaded sessions need one.
		loaded = loaded.Clone()
	}
	loaded.NonInteractive = true
	loaded.AsyncSubagent = true

	childAgent, err := m.r.teamForSession(loaded).Agent(loaded.AgentName)
	if err != nil {
		return fail(err)
	}
	reservation, err := m.r.sessionDrivers.PrepareRestore(ctx, loaded)
	if busy, ok := errors.AsType[*capacityWaitError](err); ok {
		return &capacityWaitError{capacity: fail(busy.capacity), busy: busy.busy, superseded: busy.superseded}
	}
	if err != nil {
		return fail(err)
	}
	defer reservation.Discard()
	driver := reservation.driver
	driver.SetPreStartErrorGate(func() error { return m.admitChildRun(id) }, func() { m.abortChildStart(id) })
	unwatch := driver.OnStarted(func() { m.markChildRunning(id) })

	m.mu.Lock()
	current := m.children[id]
	if m.closed || current == nil || current.durable.Node.State == subagent.NodeStopped || m.sessionStoppingLocked(sessionID) {
		m.mu.Unlock()
		unwatch()
		_ = m.r.sessionDrivers.ReleaseDriver(context.WithoutCancel(ctx), sessionID, driver)
		return fmt.Errorf("subagent %q is no longer available", id)
	}
	if err := m.r.sessionDrivers.ActivateRestoreBatch([]*restoreDriverReservation{reservation}, nil); err != nil {
		m.mu.Unlock()
		unwatch()
		return fail(err)
	}
	oldUnwatch := current.unwatch
	current.session = nil
	current.agent = childAgent
	current.unwatch = unwatch
	m.sessions[sessionID] = &sessionSubagents{node: id}
	m.mu.Unlock()
	if oldUnwatch != nil {
		oldUnwatch()
	}
	driver.projectBackgroundProcessCount()
	return nil
}

// sendToChild delivers a message to a subagent of parentID, returning its
// display name for attribution. Subagents stay conversational after they
// respond: any non-stopped child accepts input (an idle one is re-run). It
// errors when the id is unknown, not a child of the caller, or stopped.
func (m *subagentManager) sendToChild(parentID string, id subagent.NodeID, body string) (string, error) {
	requestID, err := newSessionRequestID()
	if err != nil {
		return "", err
	}
	_, err = m.sendCommunicationToChild(m.ctx, parentID, id, body, requestID, subagent.DeliveryGuidance)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if rec := m.children[id]; rec != nil {
		return rec.name, nil
	}
	return "", nil
}

// canMessageParent verifies the parent's edge from canonical runtime or durable
// child membership. Session.ParentID alone is metadata, never a send grant.
func (m *subagentManager) canMessageParent(ctx context.Context, sess *session.Session) bool {
	if sess == nil || sess.ParentID == "" {
		return false
	}
	m.mu.Lock()
	for _, rec := range m.children {
		if rec.sessionID == sess.ID {
			allowed := rec.parentSession == sess.ParentID && rec.durable.Node.State != subagent.NodeStopped && !m.sessionStoppingLocked(sess.ID)
			m.mu.Unlock()
			return allowed
		}
	}
	m.mu.Unlock()
	reader, ok := m.r.sessionStore.(session.ChildRecordReader)
	if !ok {
		return false
	}
	record, err := reader.LoadChild(ctx, sess.ID)
	return err == nil && record.Node.SessionID == sess.ID && record.ParentSessionID == sess.ParentID && record.Node.State != subagent.NodeStopped
}

// sendCommunicationToTree is the separately-authorized instance-tree route.
// The caller's stable source session and recipient are both checked against
// the same runtime root; this does not confer read or stop authority.
func (m *subagentManager) sendCommunicationToTree(ctx context.Context, senderSessionID string, id subagent.NodeID, body, requestID string, mode subagent.DeliveryMode, senderName string) (subagent.DeliveryReceipt, error) {
	receipt := subagent.DeliveryReceipt{RequestID: requestID, Target: string(id)}
	root := m.rootSessionLockedSafe(senderSessionID)
	if root == "" {
		root = senderSessionID
	}
	transition := m.transition(root)
	if err := transition.LockContext(ctx); err != nil {
		return receipt, err
	}
	defer transition.Unlock()
	if parentDriver, ok := m.r.sessionDrivers.Lookup(senderSessionID); ok {
		if !m.r.sessionDelegationEnabledState(parentDriver.delegationState()) {
			return receipt, errSubagentsDisabled
		}
	} else if !m.r.UseSubagents() {
		return receipt, errSubagentsDisabled
	}
	senderNode := subagent.SessionRootID(senderSessionID)
	if senderSessionID != root {
		if node, tracked := m.nodeForSession(senderSessionID); tracked {
			m.mu.Lock()
			source := m.children[node]
			valid := source != nil && source.sessionID == senderSessionID && source.durable.RootSessionID == root && source.durable.Node.State != subagent.NodeStopped && !m.sessionStoppingLocked(senderSessionID)
			if live, ok := m.tree.Node(node); ok && live.State == subagent.NodeStopped {
				valid = false
			}
			m.mu.Unlock()
			if !valid {
				receipt.Rejection = "unauthorized"
				return receipt, &SessionError{Kind: SessionErrorInvalid, RequestID: requestID, Operation: SessionOperationSend, Detail: "sender instance is outside this session tree"}
			}
			senderNode = node
		} else {
			reader, ok := m.r.sessionStore.(session.ChildRecordReader)
			if !ok {
				receipt.Rejection = "unauthorized"
				return receipt, &SessionError{Kind: SessionErrorInvalid, RequestID: requestID, Operation: SessionOperationSend, Detail: "sender instance membership is unavailable"}
			}
			record, err := reader.LoadChild(ctx, senderSessionID)
			m.mu.Lock()
			stopping := m.sessionStoppingLocked(senderSessionID)
			m.mu.Unlock()
			if err != nil || record.RootSessionID != root || record.Node.SessionID != senderSessionID || record.Node.State == subagent.NodeStopped || stopping {
				receipt.Rejection = "unauthorized"
				return receipt, &SessionError{Kind: SessionErrorInvalid, RequestID: requestID, Operation: SessionOperationSend, Detail: "sender instance is outside this session tree"}
			}
			senderNode = record.Node.ID
		}
	}

	if senderNode == id {
		return receipt, &SessionError{Kind: SessionErrorInvalid, Operation: SessionOperationSend, Detail: "cannot message yourself"}
	}
	rootNode := subagent.SessionRootID(root)
	if id == rootNode {
		m.mu.Lock()
		stopping := m.sessionStoppingLocked(root)
		m.mu.Unlock()
		if stopping {
			return receipt, &SessionError{Kind: SessionErrorStopped, RequestID: requestID, Operation: SessionOperationSend, Detail: "root session is stopping"}
		}
		if driver, ok := m.r.sessionDrivers.Lookup(root); ok && driver.isStopped() {
			return receipt, &SessionError{Kind: SessionErrorStopped, RequestID: requestID, Operation: SessionOperationSend, Detail: "root session is stopped"}
		}
		rootReceipt, err := m.postAuthorizedAgentCommunication(ctx, root, agentCommunication(body, requestID, string(senderNode), senderName, mode))
		return rootReceipt, err
	}
	m.mu.Lock()
	rec := m.children[id]
	if rec == nil {
		m.mu.Unlock()
		return receipt, &SessionError{Kind: SessionErrorNotFound, RequestID: requestID, Operation: SessionOperationSend, Detail: fmt.Sprintf("no subagent with id %q", id)}
	}
	if rec.durable.RootSessionID != root || m.rootSessionLocked(rec.sessionID) != root {
		m.mu.Unlock()
		receipt.Rejection = "unauthorized"
		return receipt, &SessionError{Kind: SessionErrorInvalid, RequestID: requestID, Operation: SessionOperationSend, Detail: fmt.Sprintf("subagent %q is outside this session tree", id)}
	}
	if node, live := m.tree.Node(id); live && node.State == subagent.NodeStopped {
		rec.durable.Node.State = subagent.NodeStopped
	}
	if rec.durable.Node.State == subagent.NodeStopped || m.sessionStoppingLocked(rec.sessionID) {
		m.mu.Unlock()
		return receipt, &SessionError{Kind: SessionErrorStopped, RequestID: requestID, Operation: SessionOperationSend, Detail: fmt.Sprintf("subagent %q has been stopped; spawn a new one", id)}
	}
	targetSession := rec.sessionID
	m.mu.Unlock()
	if err := m.ensureChildDriver(ctx, id); err != nil {
		return receipt, err
	}
	return m.postAuthorizedAgentCommunication(ctx, targetSession, agentCommunication(body, requestID, string(senderNode), senderName, mode))
}

func (m *subagentManager) sendCommunicationToChild(ctx context.Context, parentID string, id subagent.NodeID, body, requestID string, mode subagent.DeliveryMode) (subagent.DeliveryReceipt, error) {
	receipt := subagent.DeliveryReceipt{RequestID: requestID, Target: string(id)}
	transition := m.transition(m.rootSessionLockedSafe(parentID))
	transition.Lock()
	defer transition.Unlock()
	parentDriver, known := m.r.sessionDrivers.Lookup(parentID)
	if (known && !m.r.sessionDelegationEnabledState(parentDriver.delegationState())) || (!known && !m.r.UseSubagents()) {
		return receipt, errSubagentsDisabled
	}
	m.mu.Lock()
	rec := m.children[id]
	if rec == nil {
		m.mu.Unlock()
		return receipt, &SessionError{Kind: SessionErrorNotFound, RequestID: requestID, Operation: SessionOperationSend, Detail: fmt.Sprintf("no subagent with id %q", id)}
	}
	if rec.parentSession != parentID {
		m.mu.Unlock()
		receipt.Rejection = "unauthorized"
		return receipt, &SessionError{Kind: SessionErrorInvalid, RequestID: requestID, Operation: SessionOperationSend, Detail: fmt.Sprintf("subagent %q is not one of yours", id)}
	}
	if rec.durable.Node.State == subagent.NodeStopped || m.sessionStoppingLocked(rec.sessionID) {
		m.mu.Unlock()
		return receipt, &SessionError{Kind: SessionErrorStopped, RequestID: requestID, Operation: SessionOperationSend, Detail: fmt.Sprintf("subagent %q has been stopped; spawn a new one", id)}
	}
	sessionID, senderName := rec.sessionID, rec.parentAgentName
	m.mu.Unlock()
	if err := m.ensureChildDriver(ctx, id); err != nil {
		return receipt, err
	}
	if parent, ok := m.r.sessionDrivers.Lookup(parentID); ok {
		senderName = parent.AgentName()
	}
	// Rejected sends are retriable with the same identity; never blindly replay
	// after ambiguous storage errors or successful inbox admission.
	return m.postAuthorizedAgentCommunication(ctx, sessionID, agentCommunication(body, requestID, parentID, senderName, mode))
}

// hasRunningSubagents reports whether a session has descendants actively
// running a turn (running/starting) anywhere in its subagent subtree. Idle,
// failed, and stopped children don't count.
func (m *subagentManager) hasRunningSubagents(sessionID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hasRunningSubagentsLocked(sessionID)
}

// hasRunningSubagentsLocked is recursive; caller holds m.mu.
func (m *subagentManager) hasRunningSubagentsLocked(sessionID string) bool {
	found := false
	m.forEachDirectChildLocked(sessionID, func(_ subagent.NodeID, rec *childRecord) bool {
		if rec.durable.Node.State == subagent.NodeStopped {
			return true
		}
		if m.r.sessionDrivers != nil {
			if d, ok := m.r.sessionDrivers.Lookup(rec.sessionID); ok {
				d.mu.Lock()
				active := d.running() || d.starting() || d.settling() || len(d.pending) != 0 || d.backgroundWorks != 0 || d.deferredCompletionReportTurnID != ""
				d.mu.Unlock()
				if active {
					found = true
					return false
				}
			}
		}
		if rec.sessionID != "" && m.hasRunningSubagentsLocked(rec.sessionID) {
			found = true
			return false
		}
		return true
	})
	return found
}

// readChild returns a snapshot of a direct subagent of parentID. It errors when
// the id is unknown or belongs to another session.
func (m *subagentManager) readChild(parentID string, id subagent.NodeID) (childRead, error) {
	return m.readOwnedChild(parentID, id, true)
}

func (m *subagentManager) readRootChild(parentID string, id subagent.NodeID) (childRead, error) {
	return m.readOwnedChild(parentID, id, false)
}

func (m *subagentManager) readOwnedChild(parentID string, id subagent.NodeID, directChild bool) (childRead, error) {
	m.mu.Lock()
	rec := m.children[id]
	if rec == nil {
		m.mu.Unlock()
		return childRead{}, fmt.Errorf("no subagent with id %q", id)
	}
	if (directChild && rec.parentSession != parentID) || m.rootSessionLocked(rec.sessionID) != m.rootSessionLocked(parentID) {
		m.mu.Unlock()
		return childRead{}, fmt.Errorf("subagent %q is not one of yours", id)
	}
	m.mu.Unlock()
	snapshot, ok := m.Read(id)
	if !ok {
		return childRead{}, fmt.Errorf("no subagent with id %q", id)
	}
	return snapshot, nil
}

func (m *subagentManager) Read(id subagent.NodeID) (childRead, bool) {
	m.mu.Lock()
	rec, ok := m.children[id]
	if !ok {
		m.mu.Unlock()
		return childRead{}, false
	}
	snapshot := childRead{childRecord: *rec, state: rec.durable.Node.State, result: rec.durable.Result, errMsg: rec.durable.Node.Error}
	m.mu.Unlock()
	if d, ok := m.r.sessionDrivers.Lookup(snapshot.sessionID); ok {
		if err := d.ensureHistory(m.r.lifetime()); err == nil {
			snapshot.session = d.session()
		}
		if snapshot.state != subagent.NodeStopped {
			d.mu.Lock()
			if d.starting() {
				snapshot.state = subagent.NodeStarting
			} else if d.running() || d.settling() {
				snapshot.state = subagent.NodeRunning
			}
			d.mu.Unlock()
		}
	} else if m.r.sessionStore != nil {
		snapshot.session, _ = readSessionOwnHistory(m.r.lifetime(), m.r.sessionStore, snapshot.sessionID)
	}
	if snapshot.session != nil {
		snapshot.result = ownAssistantResult(snapshot.session)
	}
	return snapshot, true
}

func (m *subagentManager) deleteSession(ctx context.Context, sessionID string) error {
	m.mu.Lock()
	var stopped []*childRecord
	var unwatches []func()
	deleting := map[string]bool{sessionID: true}
	pending := []string{sessionID}
	for len(pending) != 0 {
		parentID := pending[0]
		pending = pending[1:]
		m.forEachDirectChildLocked(parentID, func(_ subagent.NodeID, rec *childRecord) bool {
			if !deleting[rec.sessionID] {
				deleting[rec.sessionID] = true
				pending = append(pending, rec.sessionID)
				stopped = append(stopped, rec)
			}
			return true
		})
	}
	for id, rec := range m.children {
		if deleting[rec.sessionID] {
			_ = m.tree.Update(id, func(node *subagent.Node) {
				node.State, node.NeedsAttention, node.WaitingOn, node.BackgroundProcesses, node.AttentionID = subagent.NodeStopped, false, "", 0, ""
			})
			if rec.unwatch != nil {
				unwatches = append(unwatches, rec.unwatch)
				rec.unwatch = nil
			}
		}
	}
	// Reserve the entire cascade before releasing manager admission, including
	// descendants already stopped by an earlier, interrupted delete.
	m.r.sessionDrivers.mu.Lock()
	for id := range deleting {
		m.r.sessionDrivers.deleted[id] = struct{}{}
	}
	m.r.sessionDrivers.mu.Unlock()
	m.mu.Unlock()
	for _, unwatch := range unwatches {
		unwatch()
	}
	for _, rec := range stopped {
		m.r.sessionEvents.Delete(rec.sessionID)
		m.r.sessionDrivers.StopAll(rec.sessionID)
	}
	for _, rec := range stopped {
		if err := m.r.sessionDrivers.Delete(ctx, rec.sessionID); err != nil {
			return err
		}
	}
	for _, rec := range stopped {
		if m.r.sessionStore != nil {
			if err := m.r.sessionStore.DeleteSession(ctx, rec.sessionID); err != nil && !errors.Is(err, session.ErrNotFound) {
				return err
			}
		}
	}
	// Remove authority handles only after every descendant write/delete has
	// succeeded. Failed deletes retain their identities for the same retry.
	m.metricsMu.Lock()
	m.mu.Lock()
	for id := range deleting {
		if tracked := m.sessions[id]; tracked != nil && tracked.unwatch != nil {
			tracked.unwatch()
		}
		delete(m.sessions, id)
	}
	var targetNode subagent.NodeID
	for id, rec := range m.children {
		if rec.sessionID == sessionID {
			targetNode = id
		}
		if deleting[rec.sessionID] {
			m.deleteChildLocked(id)
		}
	}
	// Descendants precede ancestors in removal; tree is only a projection.
	for _, rec := range slices.Backward(stopped) {
		_ = m.tree.Remove(rec.durable.Node.ID)
	}
	if targetNode != "" {
		_ = m.tree.Remove(targetNode)
	}
	for _, node := range m.tree.Snapshot().Nodes {
		if node.Node.ID == subagent.SessionRootID(sessionID) {
			_ = m.tree.Remove(node.Node.ID)
		}
	}
	m.mu.Unlock()
	m.metricsMu.Unlock()
	m.persistSnapshot()
	if p := m.persistence(); p != nil {
		return p.flushNow()
	}
	return nil
}

// Close cancels every running subagent and waits for their goroutines to exit.
func (m *subagentManager) closeAdmission() {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	if m.cancel != nil {
		m.cancel()
	}
}

func (m *subagentManager) CloseContext(ctx context.Context) error {
	m.closeAdmission()
	select {
	case <-m.wg.DoneChan():
	case <-ctx.Done():
		return ctx.Err()
	}
	m.mu.Lock()
	for _, tracked := range m.sessions {
		if tracked.unwatch != nil {
			tracked.unwatch()
			tracked.unwatch = nil
		}
	}
	m.mu.Unlock()
	m.persistMu.Lock()
	persist := m.persist
	m.persistMu.Unlock()
	if persist != nil {
		return persist.closeContext(ctx)
	}
	return nil
}

func (m *subagentManager) Close() { _ = m.CloseContext(context.Background()) }

// allowedFromAgent builds the spawn allow-list for an agent from its declared
// async subagents, resolving each target's description from the team when the
// ref does not override it.
func (r *LocalRuntime) allowedFromAgent(a *agent.Agent) []subagent.AllowedSubagent {
	return r.allowedFromAgentForTeam(r.team, a)
}

func (r *LocalRuntime) allowedFromAgentForTeam(tm *team.Team, a *agent.Agent) []subagent.AllowedSubagent {
	if tm == nil || a == nil {
		return nil
	}
	refs := a.AsyncSubagents()
	allowed := make([]subagent.AllowedSubagent, 0, len(refs))
	for _, ref := range refs {
		target, err := tm.Agent(ref.Agent)
		if err != nil || target == nil {
			slog.WarnContext(r.ctx(), "Ignoring unresolved async subagent reference", "agent", a.Name(), "subagent", ref.Agent, "error", err)
			continue
		}
		desc := ref.Description
		if desc == "" {
			desc = target.Description()
		}
		allowed = append(allowed, subagent.AllowedSubagent{
			Agent:       ref.Agent,
			Name:        ref.Name,
			Description: desc,
		})
	}
	return allowed
}

// Either admission grant (sub_agents or subagents) authorizes a restored child.
func (r *LocalRuntime) restoreChildAuthorized(tm *team.Team, grantor *agent.Agent, childName string) bool {
	if grantor == nil || childName == "" {
		return false
	}
	if slices.ContainsFunc(grantor.SubAgents(), func(a *agent.Agent) bool { return a != nil && a.Name() == childName }) {
		return true
	}
	for _, ref := range r.allowedFromAgentForTeam(tm, grantor) {
		if ref.Agent == childName {
			return true
		}
	}
	return false
}

// SubagentTree returns the live async subagent swarm for this runtime, used by
// the TUI to render a running-subagent tree. Never nil.
func (r *LocalRuntime) SubagentTree() *subagent.Tree {
	return r.subagents.Tree()
}

func (m *subagentManager) setAttention(sessionID, waitingOn, attentionID string) {
	m.mu.Lock()
	var id subagent.NodeID
	if tracked := m.sessions[sessionID]; tracked != nil {
		id = tracked.node
	}
	if id == "" {
		for nodeID, rec := range m.children {
			if rec.sessionID == sessionID {
				id = nodeID
				break
			}
		}
	}
	changed := false
	if id != "" {
		if current, ok := m.tree.Node(id); ok {
			nextNeeds, nextWaiting, nextAttention := current.NeedsAttention, current.WaitingOn, current.AttentionID
			switch current.State {
			case subagent.NodeStopped:
				nextNeeds, nextWaiting, nextAttention = false, "", ""
			case subagent.NodeFailed:
				nextNeeds, nextWaiting = true, "failed"
			default:
				nextWaiting, nextNeeds, nextAttention = waitingOn, waitingOn != "", attentionID
			}
			if nextNeeds != current.NeedsAttention || nextWaiting != current.WaitingOn || nextAttention != current.AttentionID {
				changed = true
				_ = m.tree.Update(id, func(n *subagent.Node) {
					n.NeedsAttention, n.WaitingOn, n.AttentionID = nextNeeds, nextWaiting, nextAttention
				})
			}
		}
	}
	m.mu.Unlock()
	if changed {
		m.persistSnapshot()
	}
}

// HasRunningSubagents reports whether sessionID owns any subagents that are
// actively running a turn.
func (r *LocalRuntime) HasRunningSubagents(sessionID string) bool {
	return r.subagents.hasRunningSubagents(sessionID)
}

// SubagentAttachInfo describes what a UI needs to attach a live view to an
// async subagent's sub-session.
type SubagentAttachInfo struct {
	NodeID          subagent.NodeID
	Agent           string // agent running the sub-session
	Name            string // display name (ref name or agent)
	Session         *session.Session
	ParentSessionID string
	ParentAgent     string
}

// SubagentAttachInfo resolves a subagent node id to its attach info. The
// returned session is the live object the manager drives — viewers must treat
// it as read-only. ok is false for unknown ids or subagents without a
// session (failed spawns, unresumable restores).
func (r *LocalRuntime) SubagentAttachInfo(id subagent.NodeID) (SubagentAttachInfo, bool) {
	return r.subagentAttachInfo(id, true)
}

// SubagentViewInfo resolves presentation identity without restoring execution.
func (r *LocalRuntime) SubagentViewInfo(id subagent.NodeID) (SubagentAttachInfo, bool) {
	return r.subagentAttachInfo(id, false)
}

func (r *LocalRuntime) subagentAttachInfo(id subagent.NodeID, initialize bool) (SubagentAttachInfo, bool) {
	rec, ok := r.subagents.Read(id)
	if !ok {
		return SubagentAttachInfo{}, false
	}
	if initialize && rec.state != subagent.NodeStopped {
		if err := r.subagents.ensureChildDriver(r.ctx(), id); err != nil {
			return SubagentAttachInfo{}, false
		}
		rec, ok = r.subagents.Read(id)
		if !ok || rec.session == nil {
			return SubagentAttachInfo{}, false
		}
	}
	info := SubagentAttachInfo{
		NodeID:          id,
		Name:            rec.name,
		Session:         rec.session,
		ParentSessionID: rec.parentSession,
		ParentAgent:     rec.parentAgentName,
	}
	if rec.agent != nil {
		info.Agent = rec.agent.Name()
	}
	if node, ok := r.subagents.tree.Node(id); ok {
		if info.Agent == "" {
			info.Agent = node.Agent
		}
		if info.ParentAgent == "" {
			if parent, ok := r.subagents.tree.Node(node.Parent); ok {
				info.ParentAgent = parent.Agent
			}
		}
	}
	return info, true
}

// SubagentNodeForSession returns the subagent node backing a child
// sub-session, when this runtime's manager tracks one for it. Lets the TUI
// resolve session links (e.g. a nested tab's "parent" link) to an attachable
// subagent even when no tab is open for that session.
func (r *LocalRuntime) SubagentNodeForSession(sessionID string) (subagent.NodeID, bool) {
	return r.subagents.nodeForSession(sessionID)
}

// readSessionOwnHistory reads a session's own transcript without recursively
// hydrating embedded sub-sessions when the store supports OwnHistoryStore,
// falling back to GetSession only for legacy stores.
func readSessionOwnHistory(ctx context.Context, store session.Store, id string) (*session.Session, error) {
	if reader, ok := store.(session.OwnHistoryStore); ok {
		return reader.GetSessionOwnHistory(ctx, id)
	}
	return store.GetSession(ctx, id)
}
