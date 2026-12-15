package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/subagent"
)

type countingOwnHistoryStore struct {
	*session.InMemorySessionStore
	fullGets atomic.Int64
	ownGets  atomic.Int64
}

func (s *countingOwnHistoryStore) GetSession(ctx context.Context, id string) (*session.Session, error) {
	s.fullGets.Add(1)
	return s.InMemorySessionStore.GetSession(ctx, id)
}

func (s *countingOwnHistoryStore) GetSessionOwnHistory(ctx context.Context, id string) (*session.Session, error) {
	s.ownGets.Add(1)
	return s.InMemorySessionStore.GetSessionOwnHistory(ctx, id)
}

func TestNonRecursiveSessionLookupsAvoidFullGetSession(t *testing.T) {
	t.Parallel()

	store := &countingOwnHistoryStore{InMemorySessionStore: session.NewInMemorySessionStore().(*session.InMemorySessionStore)}
	sess := session.New(session.WithID("large-root"), session.WithTitle("initial"))
	require.NoError(t, store.AddSession(t.Context(), sess))

	sm := NewSessionManager(t.Context(), nil, store, 0, nil)

	// 1. UpdateSessionTitle (editSession) should use GetSessionOwnHistory, never recursive GetSession.
	require.NoError(t, sm.UpdateSessionTitle(t.Context(), "large-root", "renamed"))
	assert.Zero(t, store.fullGets.Load(), "UpdateSessionTitle must not call recursive GetSession")
	assert.GreaterOrEqual(t, store.ownGets.Load(), int64(1))

	// 2. ExportSessionForRecovery should use GetSessionOwnHistory, never recursive GetSession.
	recovered, err := sm.ExportSessionForRecovery(t.Context(), "large-root")
	require.NoError(t, err)
	assert.Equal(t, "large-root", recovered["id"])
	assert.Zero(t, store.fullGets.Load(), "ExportSessionForRecovery must not call recursive GetSession")

	// 3. DeleteSession should use GetSessionOwnHistory, never recursive GetSession.
	require.NoError(t, sm.DeleteSession(t.Context(), "large-root"))
	assert.Zero(t, store.fullGets.Load(), "DeleteSession must not call recursive GetSession")
}

func TestSessionEventStreamCoalescesTreeEvents(t *testing.T) {
	t.Parallel()

	t.Run("tree stream coalesces bursts and preserves ordering before non-tree events and close", func(t *testing.T) {
		t.Parallel()
		updates := make(chan runtime.TreeUpdate, 16)
		handle := &httpSession{
			id: "tree-coalesce",
			attach: runtime.Observation{
				Initial: []runtime.SessionSnapshot{{
					Session: session.New(session.WithID("tree-coalesce")),
					Status:  runtime.SessionStatus{SessionID: "tree-coalesce", State: runtime.SessionStateRunning},
					Epoch:   "e1",
				}},
				TreeUpdates: updates,
			},
		}
		reg := &httpSessionRegistry{sessions: map[string]*httpSession{"tree-coalesce": handle}}
		s, _ := newSessionHTTPServer(t, reg)
		ts := httptest.NewServer(s.e)
		defer ts.Close()

		// Queue burst 1 (3 tree events), then a non-tree barrier, then burst 2 (2 tree events), then close.
		for _, state := range []subagent.NodeState{subagent.NodeStarting, subagent.NodeRunning, subagent.NodeIdle} {
			ev := runtime.SessionEvent{
				SessionID: "tree-coalesce",
				Event:     runtime.SubagentTree(subagent.Snapshot{Root: "root:tree-coalesce", Nodes: []subagent.NodeSnapshot{{Node: subagent.Node{ID: "root:tree-coalesce", State: state}}}}),
			}
			updates <- runtime.TreeUpdate{Event: &ev}
		}
		barrier := runtime.SessionEvent{
			SessionID: "tree-coalesce",
			Event:     runtime.StreamStopped("tree-coalesce", "root", "done"),
		}
		updates <- runtime.TreeUpdate{Event: &barrier}
		for _, state := range []subagent.NodeState{subagent.NodeRunning, subagent.NodeCompleted} {
			ev := runtime.SessionEvent{
				SessionID: "tree-coalesce",
				Event:     runtime.SubagentTree(subagent.Snapshot{Root: "root:tree-coalesce", Nodes: []subagent.NodeSnapshot{{Node: subagent.Node{ID: "root:tree-coalesce", State: state}}}}),
			}
			updates <- runtime.TreeUpdate{Event: &ev}
		}
		close(updates)

		resp, err := http.Get(ts.URL + "/api/v2/sessions/tree-coalesce/events?tree=true")
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)

		var eventTypes []string
		var treeStates []subagent.NodeState
		for _, line := range strings.Split(string(body), "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var msg struct {
				Type     string `json:"type"`
				Envelope *struct {
					Event json.RawMessage `json:"event"`
				} `json:"envelope"`
			}
			require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &msg))
			if msg.Type != "event" || msg.Envelope == nil {
				continue
			}
			var typed struct {
				Type string `json:"type"`
			}
			require.NoError(t, json.Unmarshal(msg.Envelope.Event, &typed))
			eventTypes = append(eventTypes, typed.Type)
			if typed.Type == "subagent_tree" {
				var ev runtime.SubagentTreeEvent
				require.NoError(t, json.Unmarshal(msg.Envelope.Event, &ev))
				require.Len(t, ev.Snapshot.Nodes, 1)
				treeStates = append(treeStates, ev.Snapshot.Nodes[0].Node.State)
			}
		}

		assert.Equal(t, []string{"subagent_tree", "stream_stopped", "subagent_tree"}, eventTypes)
		assert.Equal(t, []subagent.NodeState{subagent.NodeIdle, subagent.NodeCompleted}, treeStates)
	})

	t.Run("non-tree sequenced stream preserves every sequenced SubagentTreeEvent", func(t *testing.T) {
		t.Parallel()
		events := make(chan runtime.SessionEvent, 8)
		handle := &httpSession{
			id: "seq-tree",
			attach: runtime.Observation{
				Initial: []runtime.SessionSnapshot{{
					Session: session.New(session.WithID("seq-tree")),
					Status:  runtime.SessionStatus{SessionID: "seq-tree", State: runtime.SessionStateRunning},
					Epoch:   "e1",
				}},
				Events: events,
			},
		}
		reg := &httpSessionRegistry{sessions: map[string]*httpSession{"seq-tree": handle}}
		s, _ := newSessionHTTPServer(t, reg)
		ts := httptest.NewServer(s.e)
		defer ts.Close()

		events <- runtime.SessionEvent{
			SessionID: "seq-tree",
			Sequence:  1,
			Event:     runtime.SubagentTree(subagent.Snapshot{Root: "root:seq-tree", Nodes: []subagent.NodeSnapshot{{Node: subagent.Node{ID: "root:seq-tree", State: subagent.NodeStarting}}}}),
		}
		events <- runtime.SessionEvent{
			SessionID: "seq-tree",
			Sequence:  2,
			Event:     runtime.SubagentTree(subagent.Snapshot{Root: "root:seq-tree", Nodes: []subagent.NodeSnapshot{{Node: subagent.Node{ID: "root:seq-tree", State: subagent.NodeRunning}}}}),
		}
		close(events)

		resp, err := http.Get(ts.URL + "/api/v2/sessions/seq-tree/events")
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		raw := string(body)
		assert.Contains(t, raw, "id: 1\n")
		assert.Contains(t, raw, "id: 2\n")
	})
}

func TestSessionTreeStreamCoalescesAcrossStreamingTokensAndDeduplicates(t *testing.T) {
	t.Parallel()
	updates := make(chan runtime.TreeUpdate, 32)
	handle := &httpSession{
		id: "coalesce-tree",
		attach: runtime.Observation{
			Initial: []runtime.SessionSnapshot{{
				Session: session.New(session.WithID("coalesce-tree"), session.WithAgentName("root")),
				Status:  runtime.SessionStatus{SessionID: "coalesce-tree", State: runtime.SessionStateRunning},
				Epoch:   "e1",
			}},
			TreeUpdates: updates,
		},
	}
	reg := &httpSessionRegistry{sessions: map[string]*httpSession{"coalesce-tree": handle}}
	s, _ := newSessionHTTPServer(t, reg)
	ts := httptest.NewServer(s.e)
	defer ts.Close()

	snap1 := subagent.Snapshot{
		Version: subagent.SnapshotVersion,
		Root:    "root:coalesce-tree",
		Nodes:   []subagent.NodeSnapshot{{Node: subagent.Node{ID: "root:coalesce-tree", Agent: "root", State: subagent.NodeRunning}}},
	}
	snap2 := subagent.Snapshot{
		Version: subagent.SnapshotVersion,
		Root:    "root:coalesce-tree",
		Nodes:   []subagent.NodeSnapshot{{Node: subagent.Node{ID: "root:coalesce-tree", Agent: "root", State: subagent.NodeIdle}}},
	}

	for i := range 5 {
		ev := runtime.SessionEvent{SessionID: "coalesce-tree", Event: runtime.SubagentTree(snap1)}
		updates <- runtime.TreeUpdate{Event: &ev}
		tok := runtime.SessionEvent{SessionID: "coalesce-tree", Event: runtime.AgentChoice("root", fmt.Sprintf("tok-%d", i), "")}
		updates <- runtime.TreeUpdate{Event: &tok}
	}
	ev2 := runtime.SessionEvent{SessionID: "coalesce-tree", Event: runtime.SubagentTree(snap2)}
	updates <- runtime.TreeUpdate{Event: &ev2}
	ev2Dup := runtime.SessionEvent{SessionID: "coalesce-tree", Event: runtime.SubagentTree(snap2)}
	updates <- runtime.TreeUpdate{Event: &ev2Dup}
	close(updates)

	resp, err := http.Get(ts.URL + "/api/v2/sessions/coalesce-tree/events?tree=true")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	raw := string(body)

	for i := range 5 {
		assert.Contains(t, raw, fmt.Sprintf("tok-%d", i))
	}
	treeCount := strings.Count(raw, `"type":"subagent_tree"`)
	assert.LessOrEqual(t, treeCount, 2, "tree events interleaved with tokens must coalesce")
	assert.GreaterOrEqual(t, treeCount, 1, "final tree state must be flushed")
	assert.Contains(t, raw, `"state":"idle"`)
}
