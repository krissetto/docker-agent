package app

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/subagent"
	"github.com/docker/docker-agent/pkg/tools"
)

type routeTestSessions struct {
	runtime.SessionRuntime
	mu        sync.Mutex
	handles   map[string]runtime.SessionHandle
	responded []runtime.InteractionResponse
}

func (s *routeTestSessions) SessionByID(id string) (runtime.SessionHandle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if h, ok := s.handles[id]; ok {
		return h, nil
	}
	return nil, &runtime.SessionError{Kind: runtime.SessionErrorNotFound, SessionID: id}
}

type routeTestHandle struct {
	*projectionSession
	mu        sync.Mutex
	responded []runtime.InteractionResponse
}

func (h *routeTestHandle) Respond(_ context.Context, resp runtime.InteractionResponse) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.responded = append(h.responded, resp)
	return nil
}

func TestDescendantInteractiveRoute_LocalForwardsAndDeduplicates(t *testing.T) {
	root := session.New(session.WithID("root-local"), session.WithAgentName("root"))
	child := session.New(session.WithID("child-local"), session.WithParentID(root.ID), session.WithAgentName("worker"))
	root.SetSubagentTree(&subagent.Snapshot{
		Root: subagent.SessionRootID(root.ID),
		Nodes: []subagent.NodeSnapshot{{
			Node:     subagent.Node{ID: subagent.SessionRootID(root.ID), SessionID: root.ID, State: subagent.NodeRunning},
			Children: []subagent.NodeSnapshot{{Node: subagent.Node{ID: "c1", Parent: subagent.SessionRootID(root.ID), SessionID: child.ID, State: subagent.NodeRunning}}},
		}},
	})
	treeEvents := make(chan runtime.SessionEvent, 8)
	var observedOpts []runtime.ObserveOptions

	rootHandle := &routeTestHandle{
		projectionSession: &projectionSession{
			id:     root.ID,
			events: make(chan runtime.SessionEvent),
			observeTree: func(context.Context) (runtime.Observation, error) {
				return runtime.Observation{
					Initial: []runtime.SessionSnapshot{
						{Session: root, Status: runtime.SessionStatus{SessionID: root.ID}},
						{
							Session: child,
							Status:  runtime.SessionStatus{SessionID: child.ID},
							Interactions: []runtime.InteractionSnapshot{{
								SessionID:     child.ID,
								InteractionID: "seed-confirm",
								Kind:          runtime.InteractionConfirmation,
								Event: &runtime.ToolCallConfirmationEvent{
									SessionID: child.ID,
									RequestID: "seed-confirm",
									ToolCall:  tools.ToolCall{ID: "tc0", Function: tools.FunctionCall{Name: "acp.claude-code.execute"}},
								},
							}},
						},
					},
					SessionsAdded: make(chan runtime.SessionSnapshot, 1),
					Events:        treeEvents,
					Cancel:        func() {},
				}, nil
			},
		},
	}
	// Wrap Observe to capture ObserveOptions.
	wrappedRoot := &observeCapturingHandle{
		routeTestHandle: rootHandle,
		onObserve: func(opts runtime.ObserveOptions) {
			if opts.Tree {
				observedOpts = append(observedOpts, opts)
			}
		},
	}
	childHandle := &routeTestHandle{projectionSession: &projectionSession{id: child.ID}}
	sessions := &routeTestSessions{handles: map[string]runtime.SessionHandle{
		root.ID:  wrappedRoot,
		child.ID: childHandle,
	}}

	a := New(t.Context(), sessions, root, runtime.SessionBinding{AgentName: "root"},
		WithRuntimeServices(&mockRuntime{}),
		WithDescendantInteractiveRoute(),
	)

	got := make(chan any, 16)
	ready := make(chan struct{})
	go a.Subscribe(t.Context(), func(msg any) { got <- msg }, SubscribeOptions{Ready: ready})
	<-ready
	a.Start(t.Context())
	treeEvents <- runtime.SessionEvent{SessionID: root.ID, Event: &runtime.SubagentCreatedEvent{SessionID: root.ID, ParentSessionID: root.ID, ChildSessionID: child.ID, NodeID: "c1"}}

	// Seeded child confirmation arrives.
	require.Eventually(t, func() bool {
		select {
		case ev := <-got:
			if c, ok := ev.(*runtime.ToolCallConfirmationEvent); ok && c.SessionID == child.ID && c.RequestID == "seed-confirm" {
				return true
			}
		default:
		}
		return false
	}, 2*time.Second, 5*time.Millisecond)

	require.NotEmpty(t, observedOpts)
	assert.True(t, observedOpts[0].TreeInteractions)

	// Duplicate replay of seed-confirm must be suppressed.
	treeEvents <- runtime.SessionEvent{
		SessionID:     child.ID,
		InteractionID: "seed-confirm",
		Event: &runtime.ToolCallConfirmationEvent{
			SessionID: child.ID,
			RequestID: "seed-confirm",
		},
	}

	// Non-ACP elicitation and non-ACP confirmation must NOT be forwarded.
	treeEvents <- runtime.SessionEvent{
		SessionID:     child.ID,
		InteractionID: "elicit-1",
		Event: &runtime.ElicitationRequestEvent{
			SessionID:     child.ID,
			RequestID:     "elicit-1",
			ElicitationID: "elicit-1",
			Message:       "Which branch?",
		},
	}
	treeEvents <- runtime.SessionEvent{
		SessionID:     child.ID,
		InteractionID: "native-1",
		Event: &runtime.ToolCallConfirmationEvent{
			SessionID: child.ID,
			RequestID: "native-1",
			ToolCall:  tools.ToolCall{ID: "tc-native", Function: tools.FunctionCall{Name: "shell"}},
		},
	}

	// Live child ACP confirmation + resolution.
	treeEvents <- runtime.SessionEvent{
		SessionID:     child.ID,
		InteractionID: "acp-live-1",
		Event: &runtime.ToolCallConfirmationEvent{
			SessionID:      child.ID,
			RequestID:      "acp-live-1",
			ToolCall:       tools.ToolCall{ID: "tc-acp", Function: tools.FunctionCall{Name: "acp.claude-code.execute"}},
			ToolDefinition: tools.Tool{Name: "acp.claude-code.execute", Metadata: map[string]string{"acp_approval_only": "true"}},
		},
	}
	var live *runtime.ToolCallConfirmationEvent
	require.Eventually(t, func() bool {
		select {
		case ev := <-got:
			switch v := ev.(type) {
			case *runtime.ElicitationRequestEvent:
				t.Fatalf("unexpected non-ACP elicitation forwarded: %+v", v)
			case *runtime.ToolCallConfirmationEvent:
				if v.RequestID == "seed-confirm" {
					t.Fatalf("duplicate confirmation was forwarded")
				}
				if v.RequestID == "native-1" {
					t.Fatalf("unexpected non-ACP confirmation forwarded")
				}
				if v.RequestID == "acp-live-1" {
					live = v
					return true
				}
			}
		default:
		}
		return false
	}, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, child.ID, live.SessionID)

	// Resolution clears and prevents replay resurrection.
	treeEvents <- runtime.SessionEvent{
		SessionID: child.ID,
		Event:     &runtime.InteractionResolvedEvent{SessionID: child.ID, InteractionID: "acp-live-1", Reason: runtime.InteractionResponded},
	}
	require.Eventually(t, func() bool {
		select {
		case ev := <-got:
			if r, ok := ev.(*runtime.InteractionResolvedEvent); ok && r.InteractionID == "acp-live-1" {
				return true
			}
		default:
		}
		return false
	}, 2*time.Second, 5*time.Millisecond)

	treeEvents <- runtime.SessionEvent{
		SessionID:     child.ID,
		InteractionID: "acp-live-1",
		Event: &runtime.ToolCallConfirmationEvent{
			SessionID: child.ID,
			RequestID: "acp-live-1",
			ToolCall:  tools.ToolCall{ID: "tc-acp", Function: tools.FunctionCall{Name: "acp.claude-code.execute"}},
		},
	}
	select {
	case ev := <-got:
		if c, ok := ev.(*runtime.ToolCallConfirmationEvent); ok && c.RequestID == "acp-live-1" {
			t.Fatalf("resolved confirmation was resurrected on replay")
		}
	case <-time.After(50 * time.Millisecond):
	}

	// Responding via SessionByID routes to childHandle.
	h, err := a.SessionRuntime().SessionByID(child.ID)
	require.NoError(t, err)
	require.NoError(t, h.Respond(t.Context(), runtime.InteractionResponse{
		InteractionID: "seed-confirm",
		Kind:          runtime.InteractionConfirmation,
		Resume:        runtime.ResumeApprove(),
	}))
	childHandle.mu.Lock()
	require.Len(t, childHandle.responded, 1)
	assert.Equal(t, "seed-confirm", childHandle.responded[0].InteractionID)
	childHandle.mu.Unlock()
}

func TestDescendantInteractiveRoute_ScopedToInteractiveRootOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []Opt
	}{
		{name: "without opt-in", opts: nil},
		{name: "read-only root", opts: []Opt{WithDescendantInteractiveRoute(), WithReadOnly()}},
		{name: "attached subagent", opts: []Opt{WithDescendantInteractiveRoute(), WithSubagentAttach(runtime.SubagentAttachInfo{NodeID: "child", ParentSessionID: "parent"})}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := session.New(session.WithID("root-scoped"), session.WithAgentName("root"))
			treeEvents := make(chan runtime.SessionEvent, 4)
			handle := &projectionSession{
				id:     root.ID,
				events: make(chan runtime.SessionEvent),
				observeTree: func(context.Context) (runtime.Observation, error) {
					return runtime.Observation{
						Initial:       []runtime.SessionSnapshot{{Session: root, Status: runtime.SessionStatus{SessionID: root.ID}}},
						SessionsAdded: make(chan runtime.SessionSnapshot, 1),
						Events:        treeEvents,
						Cancel:        func() {},
					}, nil
				},
			}
			opts := append([]Opt{WithRuntimeServices(&mockRuntime{})}, tc.opts...)
			a := New(t.Context(), &projectionSessions{session: handle}, root, runtime.SessionBinding{AgentName: "root"}, opts...)
			got := make(chan any, 8)
			ready := make(chan struct{})
			go a.Subscribe(t.Context(), func(msg any) { got <- msg }, SubscribeOptions{Ready: ready})
			<-ready
			a.Start(t.Context())

			treeEvents <- runtime.SessionEvent{
				SessionID: "child-1",
				Event:     &runtime.ToolCallConfirmationEvent{SessionID: "child-1", RequestID: "req-1"},
			}
			deadline := time.After(60 * time.Millisecond)
			for {
				select {
				case ev := <-got:
					if _, ok := ev.(*runtime.ToolCallConfirmationEvent); ok {
						t.Fatalf("unexpected child confirmation forwarded for %s", tc.name)
					}
				case <-deadline:
					return
				}
			}
		})
	}
}

type observeCapturingHandle struct {
	*routeTestHandle
	onObserve func(runtime.ObserveOptions)
}

func (h *observeCapturingHandle) Observe(ctx context.Context, opts runtime.ObserveOptions) (runtime.Observation, error) {
	if h.onObserve != nil {
		h.onObserve(opts)
	}
	return h.routeTestHandle.Observe(ctx, opts)
}
