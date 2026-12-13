package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/subagent"
	"github.com/docker/docker-agent/pkg/team"
)

// Restoring a persisted subagent swarm: normalize the stored snapshot,
// validate the complete graph and resolve every stored session before any
// driver, tree node or manager record is published, then commit the batch
// atomically.

func normalizeRestoredSnapshot(snapshot subagent.Snapshot, durability subagent.Durability, records ...session.ChildRecord) (subagent.Snapshot, error) {
	if snapshot.Version == 0 {
		snapshot.Version = subagent.SnapshotVersion
	}
	if snapshot.Version != subagent.SnapshotVersion {
		return subagent.Snapshot{}, fmt.Errorf("unsupported topology version %d", snapshot.Version)
	}
	if snapshot.Durability == "" {
		snapshot.Durability = durability
	}
	canonical := make(map[subagent.NodeID]subagent.NodeState, len(records))
	for _, record := range records {
		canonical[record.Node.ID] = record.Node.State
	}
	var normalize func([]subagent.NodeSnapshot, bool)
	normalize = func(nodes []subagent.NodeSnapshot, ancestorStopped bool) {
		for i := range nodes {
			state := nodes[i].Node.State
			nodes[i].Node.BackgroundProcesses = 0
			inheritedStop := ancestorStopped
			// Canonical stop is subtree-atomic; a later manual revival is node-local.
			if stored, ok := canonical[nodes[i].Node.ID]; ok {
				state = stored
				nodes[i].Node.State = stored
				inheritedStop = false
			}
			nodeStopped := inheritedStop || state == subagent.NodeStopped
			if nodeStopped {
				nodes[i].Node.State = subagent.NodeStopped
			} else if state == subagent.NodeStarting || state == subagent.NodeRunning {
				nodes[i].Node.State = subagent.NodeIdle
			}
			normalize(nodes[i].Children, nodeStopped)
		}
	}
	normalize(snapshot.Nodes, false)
	return snapshot, nil
}

// Restore is retained for compatibility; persisted coordination is authoritative.
func (m *subagentManager) Restore(ctx context.Context, sess *session.Session, _ subagent.Snapshot) (subagent.Snapshot, error) {
	restored, err := m.r.RestoreSubagentTree(ctx, sess)
	if err != nil {
		return subagent.Snapshot{}, err
	}
	if restored == nil {
		return subagent.Snapshot{}, nil
	}
	return *restored, nil
}

// storeDurability reports the durability of the runtime's subagent store.
func (m *subagentManager) storeDurability() subagent.Durability {
	return m.r.sessionDurability()
}

type restoredNode struct {
	snapshot        subagent.NodeSnapshot
	parentSessionID string
	parentSess      *session.Session
	childSess       *session.Session
	childAgent      *agent.Agent
	state           subagent.NodeState
}

// preflightRestore validates the complete persisted graph and resolves stored
// sessions without publishing drivers, tree nodes, or manager records.
func (m *subagentManager) preflightRestore(ctx context.Context, rootSess *session.Session, snapshot subagent.Snapshot) ([]*restoredNode, error) {
	return m.preflightRestoreForTeam(ctx, rootSess, snapshot, m.r.teamForSession(rootSess), false)
}

func (m *subagentManager) preflightRestoreForTeam(ctx context.Context, rootSess *session.Session, snapshot subagent.Snapshot, tm *team.Team, metadataOnly bool) ([]*restoredNode, error) {
	if tm == nil {
		return nil, errors.New("restored session has no pinned team environment")
	}
	expectedRoot := subagent.SessionRootID(rootSess.ID)
	if snapshot.Root != expectedRoot || len(snapshot.Nodes) != 1 || snapshot.Nodes[0].Node.ID != expectedRoot {
		return nil, fmt.Errorf("invalid restored topology: expected exactly root %q", expectedRoot)
	}
	root := snapshot.Nodes[0].Node
	if root.Parent != "" || root.SessionID != "" || root.Agent == "" {
		return nil, errors.New("invalid restored topology: malformed root")
	}
	expectedAgent := rootSess.AttributesSnapshot()[SessionAgentAttribute]
	if expectedAgent == "" {
		expectedAgent = rootSess.AgentName
	}
	if expectedAgent == "" {
		defaultAgent, err := tm.DefaultAgent()
		if err != nil {
			return nil, fmt.Errorf("invalid restored topology: resolve root agent: %w", err)
		}
		expectedAgent = defaultAgent.Name()
	}
	if root.Agent != expectedAgent {
		return nil, fmt.Errorf("invalid restored topology: root agent binding %q does not match %q", root.Agent, expectedAgent)
	}
	rootAgent, _, rootIdentityOK := identityForBinding(tm, rootSess, SessionAgentAttribute, SessionAgentIDAttribute)
	if !rootIdentityOK {
		return nil, fmt.Errorf("invalid restored topology: root agent identity %q cannot be resolved", root.Agent)
	}

	// Validate the persisted graph independently of the current team config.
	// Config drift may stop nodes below, but must never hide corruption.
	seenIDs := map[subagent.NodeID]struct{}{expectedRoot: {}}
	seenSessions := map[string]struct{}{}
	var validateStructure func([]subagent.NodeSnapshot, subagent.Node) error
	validateStructure = func(nodes []subagent.NodeSnapshot, parent subagent.Node) error {
		for _, snap := range nodes {
			node := snap.Node
			if node.ID == "" || node.Agent == "" {
				return errors.New("invalid restored topology: child id and agent are required")
			}
			terminalSessionless := node.SessionID == "" && (node.State == subagent.NodeFailed || node.State == subagent.NodeStopped)
			if node.SessionID == "" && !terminalSessionless {
				return errors.New("invalid restored topology: active child session id is required")
			}
			if terminalSessionless && len(snap.Children) != 0 {
				return errors.New("invalid restored topology: sessionless terminal child cannot have descendants")
			}
			if node.Parent != parent.ID {
				return fmt.Errorf("invalid restored topology: node %q parent %q does not match enclosing %q", node.ID, node.Parent, parent.ID)
			}
			if _, duplicate := seenIDs[node.ID]; duplicate {
				return fmt.Errorf("invalid restored topology: duplicate or cyclic node id %q", node.ID)
			}
			seenIDs[node.ID] = struct{}{}
			if node.SessionID != "" {
				if _, duplicate := seenSessions[node.SessionID]; duplicate {
					return fmt.Errorf("invalid restored topology: duplicate child session id %q", node.SessionID)
				}
				seenSessions[node.SessionID] = struct{}{}
			}
			if err := validateStructure(snap.Children, node); err != nil {
				return err
			}
		}
		return nil
	}
	if err := validateStructure(snapshot.Nodes[0].Children, root); err != nil {
		return nil, err
	}

	var prepared []*restoredNode
	var walk func([]subagent.NodeSnapshot, string, *session.Session, *agent.Agent, bool) error
	walk = func(nodes []subagent.NodeSnapshot, parentSessionID string, parentSess *session.Session, parentAgent *agent.Agent, ancestorStopped bool) error {
		for _, snap := range nodes {
			node := snap.Node
			var childSess *session.Session
			if node.SessionID != "" && m.r.sessionStore != nil {
				read := func(ctx context.Context, id string) (*session.Session, error) {
					return readSessionOwnHistory(ctx, m.r.sessionStore, id)
				}
				if metadataOnly {
					read = func(ctx context.Context, id string) (*session.Session, error) {
						return session.ReadSessionMetadata(ctx, m.r.sessionStore, id)
					}
				}
				loaded, loadErr := read(ctx, node.SessionID)
				switch {
				case loadErr == nil && loaded != nil:
					if loaded.ParentID != parentSessionID {
						return fmt.Errorf("invalid restored topology: session %q parent %q does not match enclosing session", node.SessionID, loaded.ParentID)
					}
					binding := loaded.AttributesSnapshot()[SessionAgentAttribute]
					creationID := loaded.AttributesSnapshot()[SessionAgentIDAttribute]
					if binding != "" && binding != node.Agent {
						return fmt.Errorf("invalid restored topology: session %q session binding %q does not match node agent %q", node.SessionID, binding, node.Agent)
					}
					loaded = loaded.Clone()
					if binding == "" && creationID == "" && loaded.AgentName == "" {
						loaded.AgentName = node.Agent
					}
					loaded.NonInteractive, loaded.AsyncSubagent = true, true
					childSess = loaded
				case loadErr != nil && !errors.Is(loadErr, session.ErrNotFound):
					return fmt.Errorf("load restored child session %q: %w", node.SessionID, loadErr)
				}
			}

			grant := parentAgent
			if childSess != nil {
				grant, _ = recordedGrantor(tm, childSess, func() (*agent.Agent, bool) {
					if parentSess == nil {
						return parentAgent, true
					}
					a, _, ok := resolveActiveAgentForTeam(tm, parentSess)
					return a, ok
				})
			}

			state := node.State
			var activeAgent, creationAgent *agent.Agent
			var activeName string
			creationOK, activeOK := false, false
			if childSess != nil {
				creationAgent, _, creationOK = identityForBinding(tm, childSess, SessionAgentAttribute, SessionAgentIDAttribute)
				if !creationOK && childSess.AgentID == "" && childSess.AttributesSnapshot()[SessionAgentIDAttribute] == "" {
					creationAgent, _, creationOK = tm.ResolveLegacyName(node.Agent)
				}
				activeAgent, activeName, activeOK = resolveActiveAgentForTeam(tm, childSess)
				if !activeOK && childSess.AgentID == "" {
					activeAgent, activeName, activeOK = tm.ResolveLegacyName(childSess.AgentName)
				}
				if !activeOK && childSess.AgentID == "" {
					activeAgent, activeName, activeOK = tm.ResolveLegacyName(node.Agent)
				}
				if activeOK {
					childSess.AgentName, childSess.AgentID = activeName, configuredAgentID(tm, activeName)
				}
			}
			allowed := creationOK && (m.r.allowedIdentityForTeam(tm, grant, creationAgent) || grantedSyncSubAgent(grant, creationAgent))
			invalid := ancestorStopped || childSess == nil || !creationOK || !activeOK || activeAgent == nil || !allowed
			if invalid {
				state = subagent.NodeStopped
			} else {
				if state != subagent.NodeFailed && state != subagent.NodeStopped {
					state = subagent.NodeIdle
				}
			}
			entry := &restoredNode{snapshot: snap, parentSessionID: parentSessionID, parentSess: parentSess, childSess: childSess, childAgent: activeAgent, state: state}
			if invalid {
				entry.childAgent = nil
			}
			prepared = append(prepared, entry)
			if err := walk(snap.Children, node.SessionID, childSess, entry.childAgent, invalid); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(snapshot.Nodes[0].Children, rootSess.ID, rootSess, rootAgent, false); err != nil {
		return nil, err
	}

	return prepared, nil
}

// RestoreSubagentTree rebuilds the subagent swarm of a reloaded session from
// persisted coordination through confirmed dormant acquisition. Existing live
// owners are reused; no interrupted execution is replayed.
func (r *LocalRuntime) RestoreSubagentTree(ctx context.Context, sess *session.Session) (*subagent.Snapshot, error) {
	if sess == nil {
		return nil, &SessionError{Kind: SessionErrorInvalid, Operation: "restore_tree"}
	}
	var lease *TeamEnvironmentLease
	if r.teamEnvironments != nil {
		var err error
		lease, err = r.teamEnvironments.AcquireCurrent()
		if err != nil {
			return nil, err
		}
		defer lease.Release(context.WithoutCancel(ctx))
		ctx = environmentScopedContext(ctx, lease)
	}
	committed, err := RestoreSessionView(ctx, &localSessionRuntimeView{runtime: r}, sess.ID)
	if err != nil {
		return nil, err
	}
	return committed.Info.Session.GetSubagentTree(), nil
}

func (m *subagentManager) canonicalSnapshot(ctx context.Context, root *session.Session, legacy subagent.Snapshot) (subagent.Snapshot, []session.ChildRecord, error) {
	return m.canonicalSnapshotWithLimit(ctx, root, legacy, -1, -1)
}

// canonicalSnapshotWithLimit bounds detached view hydration separately for
// total tree size (totalLimit, including stopped history) and non-stopped
// resident candidates (liveLimit). Negative limits disable the corresponding
// bound; view preparation always supplies a finite totalLimit.
func (m *subagentManager) canonicalSnapshotWithLimit(ctx context.Context, root *session.Session, legacy subagent.Snapshot, totalLimit, liveLimit int) (subagent.Snapshot, []session.ChildRecord, error) {
	capacityError := func(limit int) error {
		return &SessionError{Kind: SessionErrorCapacity, SessionID: root.ID, Operation: "restore_tree", Reason: SessionErrorReasonLimit, Limit: limit}
	}
	bounded := totalLimit >= 0 || liveLimit >= 0
	if bounded {
		if err := ctx.Err(); err != nil {
			return subagent.Snapshot{}, nil, err
		}
		// Count before any recursive normalization, merge or construction. Check
		// widths before copying them so malformed broad trees cannot grow work.
		if totalLimit == 0 || (totalLimit >= 0 && len(legacy.Nodes) > totalLimit) {
			return subagent.Snapshot{}, nil, capacityError(totalLimit)
		}
		if liveLimit == 0 {
			return subagent.Snapshot{}, nil, capacityError(liveLimit)
		}
		totalCount := len(legacy.Nodes)
		pending := append([]subagent.NodeSnapshot(nil), legacy.Nodes...)
		for len(pending) != 0 {
			if err := ctx.Err(); err != nil {
				return subagent.Snapshot{}, nil, err
			}
			node := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			if totalLimit >= 0 && len(node.Children) > totalLimit-totalCount {
				return subagent.Snapshot{}, nil, capacityError(totalLimit)
			}
			totalCount += len(node.Children)
			pending = append(pending, node.Children...)
		}
	}
	// The storage API returns all records at once; bound processing immediately
	// after that read, before allocating maps or recursively building the tree.
	records, err := m.coordination().LoadChildren(ctx, root.ID)
	if err != nil {
		return subagent.Snapshot{}, nil, err
	}
	if len(records) == 0 {
		if liveLimit >= 0 {
			liveCount := 0
			pending := append([]subagent.NodeSnapshot(nil), legacy.Nodes...)
			for len(pending) != 0 {
				if err := ctx.Err(); err != nil {
					return subagent.Snapshot{}, nil, err
				}
				node := pending[len(pending)-1]
				pending = pending[:len(pending)-1]
				if node.Node.State != subagent.NodeStopped {
					liveCount++
					if liveCount > liveLimit {
						return subagent.Snapshot{}, nil, capacityError(liveLimit)
					}
				}
				pending = append(pending, node.Children...)
			}
		}
		return legacy, nil, nil
	}
	liveRecords := 1 // include the canonical root
	if bounded {
		if err := ctx.Err(); err != nil {
			return subagent.Snapshot{}, nil, err
		}
		if totalLimit >= 0 && len(records) > totalLimit-1 {
			return subagent.Snapshot{}, nil, capacityError(totalLimit)
		}
		for _, record := range records {
			if record.Node.State != subagent.NodeStopped {
				liveRecords++
				if liveLimit >= 0 && liveRecords > liveLimit {
					return subagent.Snapshot{}, nil, capacityError(liveLimit)
				}
			}
		}
	}
	agentName := root.AttributesSnapshot()[SessionAgentAttribute]
	if agentName == "" {
		agentName = root.AgentName
	}
	if agentName == "" {
		if tm := m.r.teamForSession(root); tm != nil {
			if defaultAgent, err := tm.DefaultAgent(); err == nil {
				agentName = defaultAgent.Name()
			}
		}
	}
	rootNode := subagent.Node{ID: subagent.SessionRootID(root.ID), Agent: agentName, State: subagent.NodeIdle}
	// Child records own identity, topology and lifecycle. Usage counters are
	// maintained by the tree projection, not child transition commits.
	projected := map[subagent.NodeID]subagent.Node{}
	var collectMetrics func([]subagent.NodeSnapshot)
	collectMetrics = func(nodes []subagent.NodeSnapshot) {
		for _, item := range nodes {
			projected[item.Node.ID] = item.Node
			collectMetrics(item.Children)
		}
	}
	collectMetrics(legacy.Nodes)
	mergeMetrics := func(node subagent.Node) subagent.Node {
		if projection, ok := projected[node.ID]; ok && projection.SessionID == node.SessionID {
			node.Cost = max(node.Cost, projection.Cost)
			node.InputTokens = max(node.InputTokens, projection.InputTokens)
			node.OutputTokens = max(node.OutputTokens, projection.OutputTokens)
			node.ToolCalls = max(node.ToolCalls, projection.ToolCalls)
		}
		return node
	}
	rootNode = mergeMetrics(rootNode)
	children := map[subagent.NodeID][]subagent.Node{}
	known := map[subagent.NodeID]bool{}
	for _, record := range records {
		children[record.Node.Parent] = append(children[record.Node.Parent], mergeMetrics(record.Node))
		known[record.Node.ID] = true
	}
	// A failed multi-row legacy migration is retryable: canonical rows win, but
	// not-yet-adopted nodes remain in preflight and cannot silently disappear.
	mergedCount := len(records) + 1 // include the canonical root and every record
	mergedLiveCount := liveRecords
	var mergeLegacy func([]subagent.NodeSnapshot) error
	mergeLegacy = func(nodes []subagent.NodeSnapshot) error {
		for _, item := range nodes {
			if bounded {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			if item.Node.ID != rootNode.ID && !known[item.Node.ID] {
				if totalLimit >= 0 && mergedCount >= totalLimit {
					return capacityError(totalLimit)
				}
				if liveLimit >= 0 && item.Node.State != subagent.NodeStopped && mergedLiveCount >= liveLimit {
					return capacityError(liveLimit)
				}
				mergedCount++
				if item.Node.State != subagent.NodeStopped {
					mergedLiveCount++
				}
				children[item.Node.Parent] = append(children[item.Node.Parent], item.Node)
				known[item.Node.ID] = true
			}
			if err := mergeLegacy(item.Children); err != nil {
				return err
			}
		}
		return nil
	}
	if err := mergeLegacy(legacy.Nodes); err != nil {
		return subagent.Snapshot{}, nil, err
	}
	var build func(subagent.Node, map[subagent.NodeID]bool) (subagent.NodeSnapshot, error)
	build = func(node subagent.Node, seen map[subagent.NodeID]bool) (subagent.NodeSnapshot, error) {
		if bounded {
			if err := ctx.Err(); err != nil {
				return subagent.NodeSnapshot{}, err
			}
		}
		if seen[node.ID] {
			return subagent.NodeSnapshot{}, errors.New("cyclic child records")
		}
		seen[node.ID] = true
		snap := subagent.NodeSnapshot{Node: node}
		for _, child := range children[node.ID] {
			branch, err := build(child, seen)
			if err != nil {
				return snap, err
			}
			snap.Children = append(snap.Children, branch)
		}
		return snap, nil
	}
	visited := map[subagent.NodeID]bool{}
	snap, err := build(rootNode, visited)
	if err == nil {
		for _, record := range records {
			if !visited[record.Node.ID] {
				return subagent.Snapshot{}, nil, fmt.Errorf("invalid restored topology: unreachable canonical child %q", record.Node.ID)
			}
		}
	}
	return subagent.Snapshot{Version: subagent.SnapshotVersion, Durability: m.storeDurability(), Root: rootNode.ID, Nodes: []subagent.NodeSnapshot{snap}}, records, err
}

func resolveActiveAgentForTeam(tm *team.Team, sess *session.Session) (*agent.Agent, string, bool) {
	if sess == nil || tm == nil {
		return nil, "", false
	}
	if sess.AgentID != "" {
		return tm.ResolveIdentity(sess.AgentID)
	}
	name := sess.AgentName
	if name == "" {
		name, _ = sess.Attribute(SessionAgentAttribute)
	}
	return tm.ResolveLegacyName(name)
}

// transfer_task authority: sub_agents, matched by name.
func grantedSyncSubAgent(grantor, child *agent.Agent) bool {
	return grantor != nil && child != nil && slices.ContainsFunc(grantor.SubAgents(), func(a *agent.Agent) bool { return a != nil && a.Name() == child.Name() })
}

// Legacy rows lack grantor provenance; recorded identities must never fall back.
func recordedGrantor(tm *team.Team, child *session.Session, activeParent func() (*agent.Agent, bool)) (*agent.Agent, bool) {
	attrs := child.AttributesSnapshot()
	name, id := attrs[SessionParentAgentAttribute], attrs[SessionParentAgentIDAttribute]
	if name == "" && id == "" {
		return activeParent()
	}
	grantor, _, ok := resolveAgentIdentity(tm, id, name)
	if !ok || grantor == nil {
		return nil, false
	}
	return grantor, true
}
