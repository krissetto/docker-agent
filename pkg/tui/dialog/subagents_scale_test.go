package dialog

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/subagent"
)

func syntheticDialogTree(depth, fanout int) []subagent.NodeSnapshot {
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
			if id == 1 || id == 500 {
				state = subagent.NodeRunning
			}
			nodes = append(nodes, subagent.NodeSnapshot{
				Node: subagent.Node{
					ID:        subagent.NodeID(fmt.Sprintf("dlg-%04d", id)),
					Agent:     "worker",
					SessionID: fmt.Sprintf("dlg-sess-%04d", id),
					State:     state,
				},
				Children: build(d - 1),
			})
		}
		return nodes
	}
	return build(depth)
}

func TestSubagentsDialogRowCacheParityAtScale(t *testing.T) {
	t.Parallel()

	// 4^1 + 4^2 + 4^3 + 4^4 + 4^5 = 1,364 nodes.
	nodes := syntheticDialogTree(5, 4)
	dlg := NewSubagentsDialog(nodes, nil).(*subagentsDialog)
	// Expand all branches so all 1,364 rows are rendered.
	clear(dlg.collapsed)
	dlg.rebuild("")
	dlg.SetSize(100, 30)
	require.Equal(t, 1364, len(dlg.rows))

	firstView := dlg.View()
	require.True(t, dlg.rowCache.valid)

	// Cached View() matches cold render identically.
	secondView := dlg.View()
	require.Equal(t, firstView, secondView)

	// Moving selection updates only old/new selected rows and matches cold render.
	dlg.move(5)
	incrementalMove := dlg.View()
	dlg.rowCache.valid = false
	coldMove := dlg.View()
	require.Equal(t, coldMove, incrementalMove)

	// Advancing spinner frame updates only active rows and matches cold render.
	dlg.spinnerFrame = "⠙"
	incrementalSpin := dlg.View()
	dlg.rowCache.valid = false
	coldSpin := dlg.View()
	require.Equal(t, coldSpin, incrementalSpin)
}
