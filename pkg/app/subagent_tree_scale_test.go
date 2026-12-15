package app

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/subagent"
)

func buildSynthetic4AryTree(rootSessionID string, depth int) (*subagent.Snapshot, []string) {
	rootID := subagent.SessionRootID(rootSessionID)
	var allSessions []string
	var nextID int
	var build func(parent subagent.NodeID, level int) []subagent.NodeSnapshot
	build = func(parent subagent.NodeID, level int) []subagent.NodeSnapshot {
		if level == 0 {
			return nil
		}
		children := make([]subagent.NodeSnapshot, 4)
		for i := range 4 {
			nextID++
			sid := fmt.Sprintf("child-%04d", nextID)
			nid := subagent.NodeID(fmt.Sprintf("node-%04d", nextID))
			allSessions = append(allSessions, sid)
			children[i] = subagent.NodeSnapshot{
				Node: subagent.Node{
					ID:        nid,
					Parent:    parent,
					SessionID: sid,
					Agent:     "worker",
					State:     subagent.NodeIdle,
				},
				Children: build(nid, level-1),
			}
		}
		return children
	}
	root := subagent.NodeSnapshot{
		Node: subagent.Node{
			ID:        rootID,
			SessionID: rootSessionID,
			Agent:     "root",
			State:     subagent.NodeIdle,
		},
		Children: build(rootID, depth),
	}
	return &subagent.Snapshot{Root: rootID, Nodes: []subagent.NodeSnapshot{root}}, allSessions
}

func countSnapshotNodes(nodes []subagent.NodeSnapshot) int {
	total := len(nodes)
	for _, n := range nodes {
		total += countSnapshotNodes(n.Children)
	}
	return total
}

func TestTreeWatchMergedScale1365Nodes(t *testing.T) {
	t.Parallel()

	// 1 + 4 + 16 + 64 + 256 + 1024 = 1365 nodes.
	base, allSessions := buildSynthetic4AryTree("root-scale", 5)
	require.Equal(t, 1365, countSnapshotNodes(base.Nodes))
	require.Len(t, allSessions, 1364)

	w := newTreeWatch("root-scale")
	// Seed rootTree with only the root so graftMissing must graft all 1,364 base nodes.
	w.rootTree = &subagent.Snapshot{
		Root: base.Root,
		Nodes: []subagent.NodeSnapshot{
			{Node: base.Nodes[0].Node},
		},
	}
	for _, sid := range allSessions {
		w.sessions[sid] = &watchedSession{known: true, agent: "worker"}
	}
	// Also add 10 newly created children via w.order under leaf sessions.
	now := time.Now()
	for i := range 10 {
		parentSID := allSessions[len(allSessions)-1-i]
		childSID := fmt.Sprintf("new-leaf-%02d", i)
		w.created[childSID] = &runtime.SubagentCreatedEvent{
			NodeID:          subagent.NodeID("new-node-" + childSID),
			ParentSessionID: parentSID,
			ChildSessionID:  childSID,
			CreatedAt:       now,
		}
		w.order = append(w.order, childSID)
		w.sessions[childSID] = &watchedSession{known: true, agent: "worker", running: true}
	}

	start := time.Now()
	merged := w.merged(base)
	elapsed := time.Since(start)

	require.NotNil(t, merged)
	assert.Equal(t, 1375, countSnapshotNodes(merged.Nodes))
	assert.Less(t, elapsed, 2*time.Second, "1365-node treeWatch.merged should be O(S)")

	// Verify treeHasUnplaced is also O(S) and reports false when all are placed.
	sess := session.New(session.WithID("root-scale"))
	sess.SetSubagentTree(base)
	a := &App{}
	a.currentState = sessionState{session: sess}
	assert.False(t, a.treeHasUnplaced(w))

	// Add an unplaced session and verify treeHasUnplaced detects it.
	w.sessions["orphan-session"] = &watchedSession{known: true}
	assert.True(t, a.treeHasUnplaced(w))
}

func TestMergeEventsCoalescesSubagentTreeAndTokenUsage(t *testing.T) {
	t.Parallel()

	a := &App{}
	t1 := runtime.SubagentTree(subagent.Snapshot{Root: "root:1", Nodes: []subagent.NodeSnapshot{{Node: subagent.Node{ID: "root:1", State: subagent.NodeStarting}}}})
	t2 := runtime.SubagentTree(subagent.Snapshot{Root: "root:1", Nodes: []subagent.NodeSnapshot{{Node: subagent.Node{ID: "root:1", State: subagent.NodeRunning}}}})
	t3 := runtime.SubagentTree(subagent.Snapshot{Root: "root:1", Nodes: []subagent.NodeSnapshot{{Node: subagent.Node{ID: "root:1", State: subagent.NodeIdle}}}})
	barrier := runtime.StreamStopped("root", "agent", "done")

	assert.True(t, a.shouldThrottle(t1))
	assert.False(t, a.shouldThrottle(barrier))

	merged := a.mergeEvents([]any{t1, t2, barrier, t3})
	require.Len(t, merged, 3)
	assert.Equal(t, t2, merged[0], "consecutive SubagentTreeEvents coalesce to latest before barrier")
	assert.Equal(t, barrier, merged[1], "lifecycle barrier preserves ordering")
	assert.Equal(t, t3, merged[2])

	u1 := runtime.NewTokenUsageEvent("s1", "agent", &runtime.Usage{ContextLength: 100})
	u2 := runtime.NewTokenUsageEvent("s1", "agent", &runtime.Usage{ContextLength: 250})
	uOther := runtime.NewTokenUsageEvent("s2", "agent", &runtime.Usage{ContextLength: 50})
	assert.True(t, a.shouldThrottle(u1))
	mergedUsage := a.mergeEvents([]any{u1, u2, uOther})
	require.Len(t, mergedUsage, 2)
	assert.Equal(t, u2, mergedUsage[0])
	assert.Equal(t, uOther, mergedUsage[1])
}

func TestEmitSubagentTreeViewDeduplicatesIdenticalSnapshots(t *testing.T) {
	t.Parallel()

	sess := session.New(session.WithID("dedup-root"))
	snap := &subagent.Snapshot{
		Root:  subagent.SessionRootID("dedup-root"),
		Nodes: []subagent.NodeSnapshot{{Node: subagent.Node{ID: subagent.SessionRootID("dedup-root"), SessionID: "dedup-root", State: subagent.NodeIdle}}},
	}
	sess.SetSubagentTree(snap)

	a := &App{
		events: make(chan any, 8),
	}
	a.currentState = sessionState{session: sess}
	a.bridgeEpoch.Store(1)

	ctx := context.Background()
	a.emitSubagentTreeView(ctx, 1)
	a.emitSubagentTreeView(ctx, 1) // identical snapshot, same epoch -> deduplicated
	require.Len(t, a.events, 1)

	// Changing state emits again.
	snap2 := &subagent.Snapshot{
		Root:  subagent.SessionRootID("dedup-root"),
		Nodes: []subagent.NodeSnapshot{{Node: subagent.Node{ID: subagent.SessionRootID("dedup-root"), SessionID: "dedup-root", State: subagent.NodeRunning}}},
	}
	sess.SetSubagentTree(snap2)
	a.emitSubagentTreeView(ctx, 1)
	require.Len(t, a.events, 2)

	// New epoch emits even if snapshot is unchanged.
	a.bridgeEpoch.Store(2)
	a.emitSubagentTreeView(ctx, 2)
	require.Len(t, a.events, 3)
}
