package server

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/subagent"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestRemoteTreeInteractionsOptInSeam(t *testing.T) {
	dir := t.TempDir()
	store := session.NewInMemorySessionStore()
	acpStream := &interactionStream{responses: []chat.MessageStreamResponse{{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{ToolCalls: []tools.ToolCall{{ID: "confirm", Type: "function", Function: tools.FunctionCall{Name: "acp_tool", Arguments: "{}"}}}}}}}, {Choices: []chat.MessageStreamChoice{{FinishReason: chat.FinishReasonToolCalls}}}}}
	prov := &interactionProvider{streams: []chat.MessageStream{acpStream, stopStream()}}
	tool := tools.Tool{Name: "acp_tool", Metadata: map[string]string{"acp_approval_only": "true"}, Parameters: map[string]any{}, Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
		return tools.ResultSuccess("ok"), nil
	}}
	workerAgent := agent.New("worker", "prompt", agent.WithModel(prov), agent.WithToolSets(interactionToolSet{tool}))
	rootAgent := agent.New("root", "prompt", agent.WithModel(prov), agent.WithSubAgents(workerAgent))
	rt, err := runtime.NewLocalRuntime(t.Context(), team.New(team.WithAgents(rootAgent, workerAgent)), runtime.WithSessionStore(store), runtime.WithWorkingDir(dir))
	require.NoError(t, err)
	owner := runtime.NewSessionRuntimeSupervisor(rt)
	defer func() { _ = owner.Shutdown(t.Context()) }()

	sm := NewSessionManager(t.Context(), nil, store, 0, nil, WithSessionRuntime(owner.Runtime()))
	httpSrv := httptest.NewServer(NewWithManager(sm, "", WithCacheWarmup(false)).e)
	defer httpSrv.Close()

	client, err := runtime.NewClient(httpSrv.URL, runtime.WithHTTPClient(httpSrv.Client()))
	require.NoError(t, err)
	transport, err := runtime.NewSessionTransport(client, runtime.WithSelectedSessionHistory())
	require.NoError(t, err)

	rootHandle, err := transport.CreateSession(t.Context(), session.New(session.WithWorkingDir(dir)), runtime.SessionBinding{AgentName: "root"})
	require.NoError(t, err)
	rootSess, err := store.GetSession(t.Context(), rootHandle.ID())
	require.NoError(t, err)

	childHandle, err := transport.CreateSession(t.Context(), session.New(session.WithParentID(rootSess.ID), session.WithWorkingDir(dir)), runtime.SessionBinding{AgentName: "worker"})
	require.NoError(t, err)
	childSess, err := store.GetSession(t.Context(), childHandle.ID())
	require.NoError(t, err)

	rtTree := rt.SubagentTree()
	_ = rtTree.Add(subagent.Node{
		ID:        subagent.SessionRootID(rootSess.ID),
		SessionID: rootSess.ID,
		Agent:     "root",
		State:     subagent.NodeRunning,
	})
	require.NoError(t, rtTree.Add(subagent.Node{
		ID:        "child-node",
		Parent:    subagent.SessionRootID(rootSess.ID),
		SessionID: childSess.ID,
		Agent:     "worker",
		State:     subagent.NodeRunning,
	}))

	// Attach a remote App with WithSelectedSessionHistory() + WithDescendantInteractiveRoute().
	committed := runtime.CommittedSessionView{
		SessionHandle: rootHandle,
		Info: runtime.PreparedSessionViewInfo{
			SessionID:     rootSess.ID,
			RootSessionID: rootSess.ID,
			Session:       rootSess,
			WorkingDir:    rootSess.WorkingDir,
			Binding:       runtime.SessionBinding{AgentName: "root"},
		},
	}
	application, err := app.NewResolved(t.Context(), transport, committed, app.WithRuntimeServices(rt), app.WithDescendantInteractiveRoute())
	require.NoError(t, err)
	defer application.Close()

	got := make(chan any, 32)
	ready := make(chan struct{})
	go application.Subscribe(t.Context(), func(msg any) { got <- msg }, app.SubscribeOptions{Ready: ready})
	<-ready
	application.Start(t.Context())

	// Trigger a real tool confirmation on the child session.
	_, err = childHandle.Submit(t.Context(), runtime.TurnInput{Content: "run danger"})
	require.NoError(t, err)

	var forwarded *runtime.ToolCallConfirmationEvent
	require.Eventually(t, func() bool {
		select {
		case ev := <-got:
			if c, ok := ev.(*runtime.ToolCallConfirmationEvent); ok && c.SessionID == childSess.ID {
				forwarded = c
				return true
			}
		default:
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, childSess.ID, forwarded.SessionID)

	// Verify baseline Initial.Interactions is also populated when TreeInteractions=true on metadata projection.
	obs, err := committed.SessionHandle.Observe(t.Context(), runtime.ObserveOptions{Tree: true, OrderedTree: true, TreeInteractions: true})
	require.NoError(t, err)
	var foundBaseline bool
	for _, snap := range obs.Initial {
		if snap.Status.SessionID == childSess.ID && len(snap.Interactions) == 1 && snap.Interactions[0].InteractionID == forwarded.RequestID {
			foundBaseline = true
		}
	}
	obs.Cancel()
	assert.True(t, foundBaseline, "metadata tree baseline should include pending child interaction when TreeInteractions=true")

	// Respond via the remote transport for the child session.
	remoteChild, err := transport.SessionByID(childSess.ID)
	require.NoError(t, err)
	require.NoError(t, remoteChild.Respond(t.Context(), runtime.InteractionResponse{
		InteractionID: forwarded.RequestID,
		Kind:          runtime.InteractionConfirmation,
		Resume:        runtime.ResumeApprove(),
	}))

	require.Eventually(t, func() bool {
		select {
		case ev := <-got:
			if r, ok := ev.(*runtime.InteractionResolvedEvent); ok && r.SessionID == childSess.ID && r.InteractionID == forwarded.RequestID {
				return true
			}
		default:
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
}
