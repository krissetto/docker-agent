package tui

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/page/chat"
	"github.com/docker/docker-agent/pkg/tui/service/supervisor"
	"github.com/docker/docker-agent/pkg/tui/service/tuistate"
	"github.com/docker/docker-agent/pkg/userconfig"
)

func TestPaneWorkspaceLayoutOrderAndFocusRestoreAcrossLaunch(t *testing.T) {
	paths.SetDataDir(t.TempDir())
	paths.SetConfigDir(t.TempDir())
	t.Cleanup(func() {
		paths.SetDataDir("")
		paths.SetConfigDir("")
	})
	require.NoError(t, userconfig.Update(func(cfg *userconfig.Config) error {
		cfg.Settings = &userconfig.Settings{RestoreTabs: new(false), ShowBanner: new(false)}
		return nil
	}))

	workingDir := t.TempDir()
	newApplication := func(ctx context.Context, id string) *app.App {
		sess := session.New(session.WithID(id), session.WithAgentName("root"), session.WithWorkingDir(workingDir))
		return app.New(ctx, nil, sess, runtime.SessionBinding{AgentName: "root"}, app.WithRuntimeServices(stubRuntime{}))
	}
	initial := newApplication(t.Context(), "third")
	firstRun := New(t.Context(), nil, initial, workingDir, nil, WithSupervisor(supervisor.New(nil))).(*appModel)

	for _, id := range []string{"first", "second"} {
		application := newApplication(t.Context(), id)
		sess := application.Session()
		require.NoError(t, firstRun.tuiStore.AddTab(t.Context(), id, workingDir))
		_, err := firstRun.supervisor.AddSession(t.Context(), application, sess, workingDir, nil)
		require.NoError(t, err)
		firstRun.createSessionComponents(id, application, sess)
	}
	tabs, active := firstRun.supervisor.GetTabs()
	firstRun.setTabs(tabs, active)
	firstRun.handleReorderTab(messages.ReorderTabMsg{FromIdx: 0, ToIdx: 2})
	_, _ = firstRun.handleSwitchTab("first")
	layout, ok := newSplitLayout("first").Insert("second", "first", splitRight)
	require.True(t, ok)
	layout.root.ratio = 0.63
	settings := chat.SidebarSettings{Collapsed: true, PreferredWidth: 37}
	firstRun.commitPaneWorkspace(layout)
	firstRun.chatPages["second"].SetSidebarSettings(settings)
	firstRun.persistPaneSidebar("second")
	_, _ = firstRun.handleSwitchTab("second")
	firstRun.Shutdown()

	require.NoError(t, userconfig.Update(func(cfg *userconfig.Config) error {
		cfg.Settings.RestoreTabs = new(true)
		return nil
	}))
	restoredInitial := newApplication(t.Context(), "third")
	secondSupervisor := supervisor.New(nil)
	restore := New(t.Context(), nil, restoredInitial, workingDir, nil,
		WithSupervisor(secondSupervisor),
		WithSessionRestorer(func(ctx context.Context, id, _ string) (SpawnedSession, error) {
			application := newApplication(ctx, id)
			return SpawnedSession{App: application, Session: application.Session(), Ownership: RuntimeBorrowed}, nil
		}),
	).(*appModel)
	t.Cleanup(restore.cleanupManagedResources)
	_ = restore.init()

	require.Len(t, restore.paneWorkspaces.order, 1, "single window model survives restart")
	activeWS := restore.paneWorkspaces.active
	require.NotNil(t, activeWS)
	require.Equal(t, []string{"first", "second"}, restore.panes.Sessions(), "split layout is restored")
	require.InDelta(t, 0.63, restore.panes.root.ratio, 0.001, "split ratios survive restart")
	require.Equal(t, "second", restore.paneFocus(), "the active pane selection is restored")
	require.Equal(t, settings, restore.chatPages["second"].GetSidebarSettings(), "tab sidebar state survives restart")
	require.NotNil(t, restore.chatPages["first"], "visible selected route is initialized")
	require.NotNil(t, restore.chatPages["second"], "visible selected route is initialized")
	require.NotNil(t, activeWS.groupByRoute["first"])
	require.NotNil(t, activeWS.groupByRoute["second"])
	require.NotNil(t, activeWS.groupByRoute["third"])
	require.Equal(t, "first", activeWS.groupByRoute["first"].selected)
	require.Equal(t, "second", activeWS.groupByRoute["second"].selected)
}

func newTestAppForRestore(t *testing.T, workingDir string, ids ...string) *appModel {
	t.Helper()
	paths.SetDataDir(t.TempDir())
	paths.SetConfigDir(t.TempDir())
	t.Cleanup(func() {
		paths.SetDataDir("")
		paths.SetConfigDir("")
	})
	require.NoError(t, userconfig.Update(func(cfg *userconfig.Config) error {
		cfg.Settings = &userconfig.Settings{RestoreTabs: new(false), ShowBanner: new(false)}
		return nil
	}))
	newApplication := func(ctx context.Context, id string) *app.App {
		sess := session.New(session.WithID(id), session.WithAgentName("root"), session.WithWorkingDir(workingDir))
		return app.New(ctx, nil, sess, runtime.SessionBinding{AgentName: "root"}, app.WithRuntimeServices(stubRuntime{}))
	}
	initial := newApplication(t.Context(), ids[0])
	m := New(t.Context(), nil, initial, workingDir, nil, WithSupervisor(supervisor.New(nil))).(*appModel)
	t.Cleanup(m.cleanupManagedResources)
	for _, id := range ids[1:] {
		application := newApplication(t.Context(), id)
		sess := application.Session()
		require.NoError(t, m.tuiStore.AddTab(t.Context(), id, workingDir))
		_, err := m.supervisor.AddSession(t.Context(), application, sess, workingDir, nil)
		require.NoError(t, err)
	}
	return m
}

func TestPaneWorkspaceV2TabGroupsRoundTripAndVisibleOnlyInit(t *testing.T) {
	workingDir := t.TempDir()
	m := newTestAppForRestore(t, workingDir, "a", "b", "c", "d")

	layout, ok := newSplitLayout("a").Insert("c", "a", splitRight)
	require.True(t, ok)
	layout.root.ratio = 0.62

	g1 := &paneGroup{tabs: []string{"a", "b"}, selected: "a"}
	g2 := &paneGroup{tabs: []string{"c", "d"}, selected: "c"}
	owner := &paneWorkspace{
		layout:       layout,
		anchor:       "a",
		focus:        "c",
		groups:       []*paneGroup{g1, g2},
		groupByRoute: map[string]*paneGroup{"a": g1, "b": g1, "c": g2, "d": g2},
	}
	m.paneWorkspaces = paneWorkspaces{
		active:  owner,
		order:   []*paneWorkspace{owner},
		byRoute: map[string]*paneWorkspace{"a": owner, "b": owner, "c": owner, "d": owner},
	}
	m.persistPaneWorkspaceState()

	saved, err := m.tuiStore.GetPaneWorkspaceState(t.Context())
	require.NoError(t, err)
	require.Equal(t, tuistate.PaneWorkspaceStateVersion, saved.Version)
	require.Len(t, saved.Workspaces, 1)
	require.Equal(t, []tuistate.PaneTabGroup{
		{Tabs: []string{"a", "b"}, SelectedSessionID: "a"},
		{Tabs: []string{"c", "d"}, SelectedSessionID: "c"},
	}, saved.Workspaces[0].Groups)

	// Reset in-memory state and restore from disk.
	m.paneWorkspaces = paneWorkspaces{}
	m.panes = splitLayout{}
	m.chatPages = make(map[string]chat.Page)
	m.pendingActiveTab = "c"
	m.restorePaneWorkspaceState(t.Context(), m.tuiStore)

	require.Len(t, m.paneWorkspaces.order, 1)
	restored := m.paneWorkspaces.active
	require.NotNil(t, restored)
	require.Equal(t, "c", restored.focus)
	require.Equal(t, []string{"a", "c"}, m.panes.Sessions())
	require.InDelta(t, 0.62, m.panes.root.ratio, 0.001)
	require.Len(t, restored.groups, 2)
	require.Equal(t, []string{"a", "b"}, restored.groups[0].tabs)
	require.Equal(t, "a", restored.groups[0].selected)
	require.Equal(t, []string{"c", "d"}, restored.groups[1].tabs)
	require.Equal(t, "c", restored.groups[1].selected)

	// ensurePaneWorkspaceComponents should initialize only visible selected routes ("a" and "c").
	_ = m.ensurePaneWorkspaceComponents()
	require.NotNil(t, m.chatPages["a"])
	require.NotNil(t, m.chatPages["c"])
	require.Nil(t, m.chatPages["b"])
	require.Nil(t, m.chatPages["d"])
}

func TestPaneWorkspaceV1MigrationPreservesSplitsAndAppendsOtherWindows(t *testing.T) {
	workingDir := t.TempDir()
	m := newTestAppForRestore(t, workingDir, "a", "b", "c", "d", "orphan")

	v1 := tuistate.PaneWorkspaceState{
		Version:               1,
		ActiveAnchorSessionID: "a",
		Workspaces: []tuistate.PaneWorkspace{
			{
				AnchorSessionID: "a",
				FocusSessionID:  "b",
				Layout: &tuistate.PaneLayoutNode{
					Axis:   uint8(splitColumns),
					Ratio:  0.7,
					First:  &tuistate.PaneLayoutNode{SessionID: "a"},
					Second: &tuistate.PaneLayoutNode{SessionID: "b"},
				},
			},
			{
				AnchorSessionID: "c",
				FocusSessionID:  "c",
				Layout: &tuistate.PaneLayoutNode{
					Axis:   uint8(splitColumns),
					Ratio:  0.5,
					First:  &tuistate.PaneLayoutNode{SessionID: "c"},
					Second: &tuistate.PaneLayoutNode{SessionID: "d"},
				},
			},
		},
	}
	require.NoError(t, m.tuiStore.SetPaneWorkspaceState(t.Context(), v1))

	m.paneWorkspaces = paneWorkspaces{}
	m.panes = splitLayout{}
	m.pendingActiveTab = "b"
	m.restorePaneWorkspaceState(t.Context(), m.tuiStore)

	require.Len(t, m.paneWorkspaces.order, 1)
	restored := m.paneWorkspaces.active
	require.NotNil(t, restored)
	require.Equal(t, "b", restored.focus)
	require.Equal(t, []string{"a", "b"}, m.panes.Sessions())
	require.InDelta(t, 0.7, m.panes.root.ratio, 0.001)
	require.Len(t, restored.groups, 2)
	require.Equal(t, []string{"a"}, restored.groups[0].tabs)
	require.Equal(t, "a", restored.groups[0].selected)
	require.Equal(t, []string{"b", "c", "d", "orphan"}, restored.groups[1].tabs)
	require.Equal(t, "b", restored.groups[1].selected)
	for _, id := range []string{"a", "b", "c", "d", "orphan"} {
		require.NotNil(t, restored.groupByRoute[id], "route %s must be in groupByRoute", id)
		require.Equal(t, restored, m.paneWorkspaces.byRoute[id])
	}
}

func TestPaneWorkspacePartialAttachmentAndFutureVersionNotClobbered(t *testing.T) {
	workingDir := t.TempDir()
	// Only "a" and "c" are attached live; "b" is persisted in tuistate but not attached.
	m := newTestAppForRestore(t, workingDir, "a", "c")
	require.NoError(t, m.tuiStore.AddTab(t.Context(), "b", workingDir))

	savedV2 := tuistate.PaneWorkspaceState{
		Version:               tuistate.PaneWorkspaceStateVersion,
		ActiveAnchorSessionID: "a",
		Workspaces: []tuistate.PaneWorkspace{{
			AnchorSessionID: "a",
			FocusSessionID:  "a",
			Layout: &tuistate.PaneLayoutNode{
				Axis:   uint8(splitColumns),
				Ratio:  0.55,
				First:  &tuistate.PaneLayoutNode{SessionID: "a"},
				Second: &tuistate.PaneLayoutNode{SessionID: "c"},
			},
			Groups: []tuistate.PaneTabGroup{
				{Tabs: []string{"a", "b"}, SelectedSessionID: "a"},
				{Tabs: []string{"c"}, SelectedSessionID: "c"},
			},
		}},
	}
	require.NoError(t, m.tuiStore.SetPaneWorkspaceState(t.Context(), savedV2))

	// Live state has edited layout/ratio and groups for "a" and "c", while "b" is missing.
	// Persisting must keep live edits AND retain "b" in its saved group.
	editedLayout, ok := newSplitLayout("c").Insert("a", "c", splitRight)
	require.True(t, ok)
	editedLayout.root.ratio = 0.72
	gC := &paneGroup{tabs: []string{"c"}, selected: "c"}
	gA := &paneGroup{tabs: []string{"a"}, selected: "a"}
	owner := &paneWorkspace{
		layout:       editedLayout,
		anchor:       "c",
		focus:        "c",
		groups:       []*paneGroup{gC, gA},
		groupByRoute: map[string]*paneGroup{"c": gC, "a": gA},
	}
	m.paneWorkspaces = paneWorkspaces{
		active:  owner,
		order:   []*paneWorkspace{owner},
		byRoute: map[string]*paneWorkspace{"c": owner, "a": owner},
	}
	m.persistPaneWorkspaceState()

	afterPartial, err := m.tuiStore.GetPaneWorkspaceState(t.Context())
	require.NoError(t, err)
	require.Len(t, afterPartial.Workspaces, 1)
	require.Equal(t, "c", afterPartial.Workspaces[0].FocusSessionID)
	require.InDelta(t, 0.72, afterPartial.Workspaces[0].Layout.Ratio, 0.001, "live ratio edit is preserved")
	require.Equal(t, []tuistate.PaneTabGroup{
		{Tabs: []string{"c"}, SelectedSessionID: "c"},
		{Tabs: []string{"a", "b"}, SelectedSessionID: "a"},
	}, afterPartial.Workspaces[0].Groups, "live group order is preserved while missing route b is retained")

	// Unreadable future version must not be clobbered on persist or crash on restore.
	future := tuistate.PaneWorkspaceState{
		Version:               99,
		ActiveAnchorSessionID: "future-anchor",
	}
	require.NoError(t, m.tuiStore.SetPaneWorkspaceState(t.Context(), future))
	m.restorePaneWorkspaceState(t.Context(), m.tuiStore)
	m.persistPaneWorkspaceState()

	afterFuture, err := m.tuiStore.GetPaneWorkspaceState(t.Context())
	require.NoError(t, err)
	require.Equal(t, future, afterFuture)
}
