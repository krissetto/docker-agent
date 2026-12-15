package tui

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/subagent"
)

func syntheticSubagentTree(depth, fanout int) []subagent.NodeSnapshot {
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
			if id%17 == 0 {
				state = subagent.NodeRunning
			}
			nodes = append(nodes, subagent.NodeSnapshot{
				Node: subagent.Node{
					ID:             subagent.NodeID(fmt.Sprintf("node-%04d", id)),
					Agent:          "worker",
					SessionID:      fmt.Sprintf("sess-%04d", id),
					State:          state,
					NeedsAttention: id%53 == 0,
				},
				Children: build(d - 1),
			})
		}
		return nodes
	}
	return build(depth)
}

func TestPanelSessionDataCountsCacheAndInvalidation(t *testing.T) {
	t.Parallel()

	// 4^1 + 4^2 + 4^3 + 4^4 + 4^5 = 1,364 nodes (+1 root = 1,365).
	nodes := syntheticSubagentTree(5, 4)
	wantTotal, wantActive, wantAttention := panelCounts(nodes)
	require.Equal(t, 1364, wantTotal)

	data := &panelSessionData{}
	data.setNodes(nodes)
	require.False(t, data.countsValid)

	total, active, attention := data.counts()
	require.True(t, data.countsValid)
	require.Equal(t, wantTotal, total)
	require.Equal(t, wantActive, active)
	require.Equal(t, wantAttention, attention)

	// Subsequent calls reuse cached counts without recomputing.
	total2, active2, attention2 := data.counts()
	require.Equal(t, wantTotal, total2)
	require.Equal(t, wantActive, active2)
	require.Equal(t, wantAttention, attention2)

	// Updating nodes invalidates cached counts.
	smaller := nodes[:1]
	data.setNodes(smaller)
	require.False(t, data.countsValid)
	t3, a3, n3 := data.counts()
	wt, wa, wn := panelCounts(smaller)
	require.Equal(t, wt, t3)
	require.Equal(t, wa, a3)
	require.Equal(t, wn, n3)
}

type ownHistoryTrackingStore struct {
	session.Store
	ownHistoryCalls int
	getSessionCalls int
}

func (s *ownHistoryTrackingStore) GetSession(ctx context.Context, id string) (*session.Session, error) {
	s.getSessionCalls++
	return s.Store.GetSession(ctx, id)
}

func (s *ownHistoryTrackingStore) GetSessionOwnHistory(ctx context.Context, id string) (*session.Session, error) {
	s.ownHistoryCalls++
	return s.Store.(session.OwnHistoryStore).GetSessionOwnHistory(ctx, id)
}

func TestReadSessionOwnHistoryPrefersNonRecursiveRead(t *testing.T) {
	t.Parallel()

	base := session.NewInMemorySessionStore()
	sess := session.New(session.WithID("root-own-history"))
	require.NoError(t, base.AddSession(t.Context(), sess))

	tracked := &ownHistoryTrackingStore{Store: base}
	got, err := readSessionOwnHistory(t.Context(), tracked, sess.ID)
	require.NoError(t, err)
	require.Equal(t, sess.ID, got.ID)
	require.Equal(t, 1, tracked.ownHistoryCalls)
	require.Equal(t, 0, tracked.getSessionCalls)
}
