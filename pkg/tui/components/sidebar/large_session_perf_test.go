package sidebar

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/subagent"
)

func syntheticSidebarNodes(depth, fanout int) []subagent.NodeSnapshot {
	id := 0
	var build func(d int) []subagent.NodeSnapshot
	build = func(d int) []subagent.NodeSnapshot {
		if d <= 0 {
			return nil
		}
		nodes := make([]subagent.NodeSnapshot, 0, fanout)
		for range fanout {
			id++
			state := subagent.NodeCompleted
			if id == 7 {
				state = subagent.NodeRunning
			}
			nodes = append(nodes, subagent.NodeSnapshot{
				Node: subagent.Node{
					ID:        subagent.NodeID(fmt.Sprintf("sb-%04d", id)),
					Agent:     "worker",
					SessionID: fmt.Sprintf("sb-sess-%04d", id),
					State:     state,
				},
				Children: build(d - 1),
			})
		}
		return nodes
	}
	return build(depth)
}

func TestSetTokenUsagePreservesPreparedTrees(t *testing.T) {
	t.Parallel()

	m := newTestSidebar(t).model
	m.SetMode(ModeVertical)
	m.SetSize(40, 30)
	m.SetSubagentTree(subagent.Snapshot{Nodes: syntheticSidebarNodes(4, 3)})
	m.SetTokenUsage(&runtime.TokenUsageEvent{
		SessionID: "root-session",
		AgentName: "root",
		Usage:     &runtime.Usage{InputTokens: 100, OutputTokens: 50},
	})
	m.View()
	m.ReconcileLayout()

	width := m.contentWidth(m.cachedNeedsScrollbar)
	beforePtr := fmt.Sprintf("%p", m.preparedTrees[width].rows)
	require.NotEmpty(t, m.preparedTrees)

	// Subsequent token usage events must not discard preparedTrees.
	m.SetTokenUsage(&runtime.TokenUsageEvent{
		SessionID: "root-session",
		AgentName: "root",
		Usage:     &runtime.Usage{InputTokens: 200, OutputTokens: 100},
	})
	require.NotNil(t, m.preparedTrees)
	require.Equal(t, beforePtr, fmt.Sprintf("%p", m.preparedTrees[width].rows))
}

func TestSyncDefaultBranchExpansionAtScale(t *testing.T) {
	t.Parallel()

	m := newTestSidebar(t).model
	// 4^1 + 4^2 + 4^3 + 4^4 + 4^5 = 1,364 nodes.
	m.subagentNodes = syntheticSidebarNodes(5, 4)
	m.syncDefaultBranchExpansion()

	// Branch containing active node sb-0007 is auto-opened; inactive branches default collapsed.
	require.False(t, m.collapsedBranches["sb-0001"])
	require.True(t, m.autoOpenedBranches["sb-0001"])
	require.True(t, m.collapsedBranches["sb-0342"])
}
