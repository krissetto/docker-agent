package tui

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service/tuistate"
	"github.com/docker/docker-agent/pkg/tui/tuitest"
	"github.com/docker/docker-agent/pkg/userconfig"
)

type startupRestoreHandle struct {
	*lifecycleHandle

	snapshot *session.Session
	baseline chan struct{}
	failed   bool
	observed atomic.Int32
}

func (h *startupRestoreHandle) Observe(ctx context.Context, options runtime.ObserveOptions) (runtime.Observation, error) {
	if options.Tree {
		return runtime.Observation{}, runtime.ErrUnsupported
	}
	h.observed.Add(1)
	if h.failed {
		return runtime.Observation{}, &runtime.SessionError{Kind: runtime.SessionErrorUnsupported, SessionID: h.id, Operation: "observe"}
	}
	if h.baseline != nil {
		select {
		case <-h.baseline:
		case <-ctx.Done():
			return runtime.Observation{}, ctx.Err()
		}
	}
	observation, err := h.lifecycleHandle.Observe(ctx, options)
	observation.Initial = []runtime.SessionSnapshot{{
		Session:            h.snapshot.Clone(),
		Status:             runtime.SessionStatus{SessionID: h.id, AgentName: "root", State: runtime.SessionStateSettled},
		TranscriptPosition: h.snapshot.ItemCount(),
	}}
	return observation, err
}

type startupRestoreSessions struct {
	*lifecycleSessions

	handles map[string]*startupRestoreHandle
}

func (s *startupRestoreSessions) SessionByID(id string) (runtime.SessionHandle, error) {
	if handle := s.handles[id]; handle != nil {
		return handle, nil
	}
	return nil, &runtime.SessionError{Kind: runtime.SessionErrorNotFound, SessionID: id}
}

func TestStartupRestoreHydratesSnapshotWithoutObservationBaseline(t *testing.T) {
	for _, sameInitial := range []bool{true, false} {
		for _, observation := range []string{"immediate", "delayed", "failed"} {
			name := "different-initial/" + observation
			if sameInitial {
				name = "same-initial/" + observation
			}
			t.Run(name, func(t *testing.T) {
				dir := t.TempDir()
				paths.SetDataDir(dir)
				paths.SetConfigDir(dir)
				t.Cleanup(func() { paths.SetDataDir(""); paths.SetConfigDir("") })
				require.NoError(t, userconfig.Update(func(cfg *userconfig.Config) error {
					cfg.Settings = &userconfig.Settings{RestoreTabs: new(true), ShowBanner: new(false)}
					return nil
				}))

				saved := session.New(session.WithID("saved-root"), session.WithAgentName("root"), session.WithTitle("Saved startup title"), session.WithWorkingDir(dir))
				saved.AddMessage(session.UserMessage("SAVED-STARTUP-TRANSCRIPT"))
				saved.SetUsage(1234, 56)
				handle := &startupRestoreHandle{lifecycleHandle: &lifecycleHandle{id: saved.ID}, snapshot: saved, failed: observation == "failed"}
				if observation == "delayed" {
					handle.baseline = make(chan struct{})
				}
				initial := saved
				if !sameInitial {
					initial = session.New(session.WithID("initial-root"), session.WithAgentName("root"), session.WithWorkingDir(dir))
				}
				sessions := &startupRestoreSessions{lifecycleSessions: newLifecycleSessions(), handles: map[string]*startupRestoreHandle{saved.ID: handle}}
				if !sameInitial {
					sessions.handles[initial.ID] = &startupRestoreHandle{lifecycleHandle: &lifecycleHandle{id: initial.ID}, snapshot: initial}
				}
				services := stubRuntime{}
				application := app.New(t.Context(), sessions, initial, runtime.SessionBinding{AgentName: "root"}, app.WithRuntimeServices(services))
				store, err := tuistate.New(t.Context())
				require.NoError(t, err)
				require.NoError(t, store.AddTab(t.Context(), saved.ID, dir))
				require.NoError(t, store.SetActiveTab(t.Context(), saved.ID))
				require.NoError(t, store.Close())

				restored := 0
				restorer := func(ctx context.Context, id, _ string) (SpawnedSession, error) {
					restored++
					require.Equal(t, saved.ID, id)
					view, err := app.NewResolved(ctx, sessions, runtime.CommittedSessionView{SessionHandle: handle, Info: runtime.PreparedSessionViewInfo{
						SessionID: id, RootSessionID: id, Session: saved, WorkingDir: dir, Binding: runtime.SessionBinding{AgentName: "root"},
					}}, app.WithRuntimeServices(services))
					return SpawnedSession{App: view, Session: saved, Ownership: RuntimeBorrowed}, err
				}
				root := New(t.Context(), nil, application, dir, func() {}, WithSessionRestorer(restorer)).(*appModel)
				driver := tuitest.New(t, &lifecycleProgramModel{root}, 120, 40)
				// A delayed observer remains blocked until the stored snapshot is visible.
				driver.WaitFor(tuitest.Contains("SAVED-STARTUP-TRANSCRIPT"))
				driver.WaitFor(tuitest.Contains("Saved startup title"))
				driver.WaitFor(tuitest.Contains("1.3K"))
				driver.Send(lifecycleProgramProbe{inspect: func(owner *appModel) {
					require.Equal(t, saved.ID, owner.supervisor.ActiveID())
					require.Equal(t, saved.ID, owner.application.Session().ID)
					require.Empty(t, owner.pendingActiveTab)
					require.Empty(t, owner.pendingRestores)
					if sameInitial {
						require.Zero(t, restored)
						require.Equal(t, 1, owner.supervisor.Count())
					} else {
						require.Equal(t, 1, restored)
						require.Equal(t, 2, owner.supervisor.Count())
					}
				}})
				require.Eventually(t, func() bool { return handle.observed.Load() == 1 }, time.Second, time.Millisecond)
				if handle.baseline != nil {
					close(handle.baseline)
					driver.WaitFor(tuitest.Contains("SAVED-STARTUP-TRANSCRIPT"))
				}
			})
		}
	}
}

func TestSavedManagedTabsAttachOnlyWhenSelected(t *testing.T) {
	dir := t.TempDir()
	paths.SetDataDir(dir)
	paths.SetConfigDir(dir)
	t.Cleanup(func() { paths.SetDataDir(""); paths.SetConfigDir("") })
	require.NoError(t, userconfig.Update(func(cfg *userconfig.Config) error {
		cfg.Settings = &userconfig.Settings{RestoreTabs: new(true), ShowBanner: new(false)}
		return nil
	}))

	store := session.NewInMemorySessionStore()
	initial := session.New(session.WithID("initial"), session.WithAgentName("root"), session.WithWorkingDir(dir))
	initial.AddMessage(session.UserMessage("INITIAL-TRANSCRIPT"))
	background := session.New(session.WithID("background"), session.WithAgentName("root"), session.WithWorkingDir(dir), session.WithTitle("Background title"))
	background.SetAttribute(runtime.SessionAgentAttribute, "root")
	background.AddMessage(session.UserMessage("BACKGROUND-TRANSCRIPT"))
	require.NoError(t, store.AddSession(t.Context(), background))
	services := storeRuntime{store: store}
	sessions := &coldRestoreSessions{lifecycleSessions: newLifecycleSessions(), store: store}
	a := app.New(t.Context(), sessions, initial, runtime.SessionBinding{AgentName: "root"}, app.WithRuntimeServices(services))

	tabs, err := tuistate.New(t.Context())
	require.NoError(t, err)
	for _, id := range []string{background.ID, "unavailable", initial.ID} {
		require.NoError(t, tabs.AddTab(t.Context(), id, dir))
	}
	require.NoError(t, tabs.SetActiveTab(t.Context(), initial.ID))
	require.NoError(t, tabs.Close())

	m := New(t.Context(), nil, a, dir, nil, WithSavedTabEntries(func(context.Context) ([]runtime.SessionSummaryEntry, error) {
		return []runtime.SessionSummaryEntry{{SessionID: background.ID, WorkingDir: dir, Title: background.Title}}, nil
	}), WithSessionRestorer(func(context.Context, string, string) (SpawnedSession, error) {
		t.Error("background tabs must not be restored on startup")
		return SpawnedSession{}, runtime.ErrUnsupported
	})).(*appModel)
	t.Cleanup(m.cleanupManagedResources)
	startupTabs, _ := m.supervisor.GetTabs()
	require.Len(t, startupTabs, 2)
	require.Equal(t, background.Title, startupTabs[0].Title)
	require.Nil(t, m.supervisor.GetRunner(background.ID).App)
	require.Equal(t, background.ID, m.pendingRestores[background.ID])
	_, err = sessions.SessionByID(background.ID)
	require.Error(t, err, "metadata-only tab must not acquire a session owner")

	driver := tuitest.New(t, &lifecycleProgramModel{m}, 120, 40)
	driver.WaitFor(tuitest.Contains("INITIAL-TRANSCRIPT"))
	driver.Send(messages.SwitchTabMsg{SessionID: background.ID})
	driver.WaitFor(tuitest.Contains("BACKGROUND-TRANSCRIPT"))
	driver.Send(lifecycleProgramProbe{inspect: func(owner *appModel) {
		require.Equal(t, background.ID, owner.supervisor.ActiveID())
		require.NotNil(t, owner.supervisor.GetRunner(background.ID).App.SessionHandle())
		require.Empty(t, owner.pendingRestores)
	}})
}

type restoreBarrierProbe struct {
	*lifecycleProgramModel

	coldResets chan string
}

func (p *restoreBarrierProbe) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	_, cmd := p.lifecycleProgramModel.Update(msg)
	if routed, ok := msg.(messages.RoutedMsg); ok && p.chatPages[routed.SessionID] == nil {
		if bridged, ok := routed.Inner.(messages.SessionRuntimeEventMsg); ok {
			if _, reset := bridged.Event.(*app.SessionResetEvent); reset {
				p.coldResets <- routed.SessionID
			}
		}
	}
	return p, cmd
}

func TestHiddenManagedSplitReacquiresMissedHistoryOnSelection(t *testing.T) {
	dir := t.TempDir()
	paths.SetDataDir(dir)
	paths.SetConfigDir(dir)
	t.Cleanup(func() { paths.SetDataDir(""); paths.SetConfigDir("") })
	require.NoError(t, userconfig.Update(func(cfg *userconfig.Config) error {
		cfg.Settings = &userconfig.Settings{RestoreTabs: new(true)}
		return nil
	}))
	ts, err := tuistate.New(t.Context())
	require.NoError(t, err)
	for _, id := range []string{"active", "left", "right"} {
		require.NoError(t, ts.AddTab(t.Context(), id, dir))
	}
	require.NoError(t, ts.SetActiveTab(t.Context(), "active"))
	require.NoError(t, ts.SetPaneWorkspaceState(t.Context(), tuistate.PaneWorkspaceState{Version: 1, Workspaces: []tuistate.PaneWorkspace{{
		AnchorSessionID: "left", FocusSessionID: "left", Layout: &tuistate.PaneLayoutNode{Ratio: 0.5, First: &tuistate.PaneLayoutNode{SessionID: "left"}, Second: &tuistate.PaneLayoutNode{SessionID: "right"}},
	}}}))
	require.NoError(t, ts.Close())

	client, err := runtime.NewClient("http://example.invalid")
	require.NoError(t, err)
	transport, err := runtime.NewSessionTransport(client, runtime.WithSelectedSessionHistory())
	require.NoError(t, err)
	handles := make(map[string]*startupRestoreHandle)
	restore := func(ctx context.Context, id, _ string) (SpawnedSession, error) {
		header := session.New(session.WithID(id), session.WithAgentName("root"), session.WithWorkingDir(dir))
		snapshot := header.Clone()
		snapshot.AddMessage(session.UserMessage("tail of " + id))
		handle := &startupRestoreHandle{lifecycleHandle: &lifecycleHandle{id: id}, snapshot: snapshot}
		handles[id] = handle
		a, err := app.NewResolved(ctx, transport, runtime.CommittedSessionView{SessionHandle: handle, Info: runtime.PreparedSessionViewInfo{
			SessionID: id, Session: header, WorkingDir: dir, Binding: runtime.SessionBinding{AgentName: "root"},
		}}, app.WithRuntimeServices(stubRuntime{}))
		return SpawnedSession{App: a, Session: header}, err
	}
	initial, err := restore(t.Context(), "active", dir)
	require.NoError(t, err)
	root := New(t.Context(), nil, initial.App, dir, nil, WithHideSidebar(), WithSessionRestorer(restore), WithSavedTabEntries(func(context.Context) ([]runtime.SessionSummaryEntry, error) {
		return []runtime.SessionSummaryEntry{{SessionID: "left"}, {SessionID: "right"}}, nil
	})).(*appModel)
	probe := &restoreBarrierProbe{&lifecycleProgramModel{root}, make(chan string, 2)}
	driver := tuitest.New(t, probe, 160, 40, tuitest.WithTimeout(3*time.Second))
	var cold []string
	for range 2 {
		select {
		case id := <-probe.coldResets:
			cold = append(cold, id)
		case <-time.After(3 * time.Second):
			t.Fatal("expected both observation barriers before selecting the inactive split workspace")
		}
	}
	require.ElementsMatch(t, []string{"left", "right"}, cold)
	driver.Send(messages.SwitchTabMsg{SessionID: "left"}).WaitFor(tuitest.Contains("tail of left")).WaitFor(tuitest.Contains("tail of right"))
	driver.Send(messages.SwitchTabMsg{SessionID: "active"}).WaitFor(tuitest.Contains("tail of active"))
	driver.Send(messages.SwitchTabMsg{SessionID: "left"}).WaitFor(tuitest.Contains("tail of left"))
	require.EqualValues(t, 1, handles["active"].observed.Load())
	for _, id := range cold {
		require.EqualValues(t, 2, handles[id].observed.Load(), "only the missed baseline should be reacquired")
	}
}
