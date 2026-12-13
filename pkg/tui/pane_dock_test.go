package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/editor"
	"github.com/docker/docker-agent/pkg/tui/components/grip"
	"github.com/docker/docker-agent/pkg/tui/components/tabbar"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/page/chat"
	"github.com/docker/docker-agent/pkg/tui/service/supervisor"
)

func newTestPaneDockModel(t *testing.T) *appModel {
	t.Helper()
	ar := animation.NewRuntime()
	rootTB := tabbar.New(ar, 20)
	edA := editor.New(nil, editor.WithAnimationRuntime(ar))
	edB := editor.New(nil, editor.WithAnimationRuntime(ar))

	layout, ok := newSplitLayout("a").Insert("b", "a", splitRight)
	require.True(t, ok)

	groupA := &paneGroup{tabs: []string{"a", "a2"}, selected: "a"}
	groupB := &paneGroup{tabs: []string{"b", "b2"}, selected: "b"}
	ws := &paneWorkspace{
		layout: layout,
		anchor: "a",
		focus:  "a",
		groups: []*paneGroup{groupA, groupB},
		groupByRoute: map[string]*paneGroup{
			"a":  groupA,
			"a2": groupA,
			"b":  groupB,
			"b2": groupB,
		},
	}

	sup := supervisor.New(nil)
	_, err := sup.AddSession(t.Context(), nil, &session.Session{ID: "a"}, "", nil)
	require.NoError(t, err)
	_, err = sup.AddSession(t.Context(), nil, &session.Session{ID: "b"}, "", nil)
	require.NoError(t, err)
	require.NotNil(t, sup.SwitchTo("a"))

	m := &appModel{
		supervisor:   sup,
		ar:           ar,
		composerGrip: grip.NewReveal(ar),
		width:        120,
		height:       40,
		tabBar:       rootTB,
		rootTabBar:   rootTB,
		panes:        layout,
		paneWorkspaces: paneWorkspaces{
			active: ws,
			order:  []*paneWorkspace{ws},
			byRoute: map[string]*paneWorkspace{
				"a":  ws,
				"a2": ws,
				"b":  ws,
				"b2": ws,
			},
		},
		editors: map[string]editor.Editor{
			"a": edA,
			"b": edB,
		},
		editor: edA,
		tabInfos: []messages.TabInfo{
			{SessionID: "a", Title: "Alpha"},
			{SessionID: "a2", Title: "Alpha Two"},
			{SessionID: "b", Title: "Beta"},
			{SessionID: "b2", Title: "Beta Two"},
		},
	}
	m.paneDocks = make(map[string]composerDock)
	m.paneShells = make(map[string]chat.SplitShellGeometry)
	return m
}

func TestPaneDockIndependentEditorValuesAndSizes(t *testing.T) {
	t.Parallel()
	m := newTestPaneDockModel(t)
	m.editors["a"].SetValue("short draft")
	m.editors["b"].SetValue("line 1\nline 2\nline 3\nline 4")

	boundsA := splitRect{X: 0, Y: 0, W: 58, H: 36}
	boundsB := splitRect{X: 60, Y: 0, W: 60, H: 36}

	dockA, _ := m.sizePaneDock("a", boundsA, chat.SplitShellGeometry{})
	dockB, _ := m.sizePaneDock("b", boundsB, chat.SplitShellGeometry{})

	// Both docks are bottom-anchored within their respective leaf bounds.
	require.Equal(t, boundsA.Y+boundsA.H, dockA.rows.contextBottom)
	require.Equal(t, boundsB.Y+boundsB.H, dockB.rows.contextBottom)
	require.Equal(t, splitRect{X: 0, W: 58}, dockA.column)
	require.Equal(t, splitRect{X: 60, W: 60}, dockB.column)

	// Pane B's multi-line draft produces a taller editor than pane A's single-line draft.
	edHeightA := dockA.rows.editorBottom - dockA.rows.editorTop
	edHeightB := dockB.rows.editorBottom - dockB.rows.editorTop
	require.Greater(t, edHeightB, edHeightA)

	// Rendered views show each pane's own session-owned editor value.
	viewA := ansi.Strip(m.paneDockView("a", dockA))
	viewB := ansi.Strip(m.paneDockView("b", dockB))
	require.Contains(t, viewA, "short draft")
	require.NotContains(t, viewA, "line 4")
	require.Contains(t, viewB, "line 1")
	require.Contains(t, viewB, "line 4")
	require.NotContains(t, viewB, "short draft")
}

func TestPaneDockAlignInputWithMessages(t *testing.T) {
	t.Parallel()
	m := newTestPaneDockModel(t)
	m.layoutSettings.AlignInputWithMessages = true

	bounds := splitRect{X: 60, Y: 2, W: 60, H: 34}
	shell := chat.SplitShellGeometry{
		TranscriptArea: chat.PresentationRect{X: 62, Y: 2, Width: 40, Height: 34},
		SidebarHandle:  chat.PresentationRect{X: 102, Y: 2, Width: 1, Height: 34},
	}

	dock, _ := m.sizePaneDock("b", bounds, shell)
	require.Equal(t, splitRect{X: 62, W: 40}, dock.column)
	require.Equal(t, bounds.Y+bounds.H, dock.rows.contextBottom)

	// Without a vertical sidebar handle, fall back to full leaf width.
	shellNoSidebar := chat.SplitShellGeometry{
		TranscriptArea: chat.PresentationRect{X: 62, Y: 2, Width: 40, Height: 34},
		SidebarHandle:  chat.PresentationRect{X: 0, Y: 0, Width: 0, Height: 0},
	}
	dockFull, _ := m.sizePaneDock("b", bounds, shellNoSidebar)
	require.Equal(t, splitRect{X: 60, W: 60}, dockFull.column)
}

func TestFocusedComposerGeometryAccessorsSplitVsSingle(t *testing.T) {
	t.Parallel()
	m := newTestPaneDockModel(t)
	m.panes = newSplitLayout("a")
	m.contentHeight = 25
	m.separatorHeight = 1
	m.tabsHeight = 1
	m.contextHeight = 1
	m.editors["a"].SetSize(100, 3)

	// Single mode ignores paneDocks and uses root geometry.
	m.paneDocks["a"] = composerDock{
		column: splitRect{X: 10, W: 50},
		rows:   composerLayout{bannerTop: 20, separatorTop: 20, tabsTop: 21, editorTop: 22, editorBottom: 25, contextBottom: 26},
	}
	require.False(t, m.panesEnabled())
	require.Equal(t, 0, m.composerColumn().X)
	require.Equal(t, m.width, m.composerColumn().W)
	require.Equal(t, 27, m.editorTop())

	// Split mode routes focused accessors to m.paneDocks[m.paneFocus()].
	layout, ok := newSplitLayout("a").Insert("b", "a", splitRight)
	require.True(t, ok)
	m.panes = layout
	require.True(t, m.panesEnabled())
	require.Equal(t, "a", m.paneFocus())
	require.Equal(t, splitRect{X: 10, W: 50}, m.composerColumn())
	require.Equal(t, 22, m.editorTop())
	require.Equal(t, 10+tabFrameOrigin(), m.tabOrigin())
	require.Equal(t, tabFrameWidth(50), m.tabWidth())
}

func TestPaneTabBarsIndependentLocalGroupsAndNavigation(t *testing.T) {
	t.Parallel()
	m := newTestPaneDockModel(t)
	_ = m.refreshWorkspaceTabs()

	tbA := m.paneTabBar("a")
	tbA2 := m.paneTabBar("a2")
	tbB := m.paneTabBar("b")
	require.NotNil(t, tbA)
	require.NotNil(t, tbB)
	require.Same(t, tbA, tbA2, "routes in the same paneGroup share one stable tab bar")
	require.NotSame(t, tbA, tbB)
	require.Same(t, tbA, m.tabBar, "m.tabBar should refer to focused pane's tab bar in split mode")

	// Independent widths and local tab lists.
	tbA.SetWidth(40)
	tbB.SetWidth(80)
	require.Equal(t, 2, tbA.Count())
	require.Equal(t, 2, tbB.Count())
	require.Contains(t, ansi.Strip(tbA.View()), "Alpha")
	require.NotContains(t, ansi.Strip(tbA.View()), "Beta")
	require.Contains(t, ansi.Strip(tbB.View()), "Beta")
	require.NotContains(t, ansi.Strip(tbB.View()), "Alpha")

	// Local tab bar keyboard navigation emits SwitchTabMsg with Workspace: false.
	cmd := tbA.Update(tea.KeyPressMsg{Code: 'n', Mod: tea.ModCtrl})
	require.NotNil(t, cmd)
	msg := cmd()
	switchMsg, ok := msg.(messages.SwitchTabMsg)
	require.True(t, ok, "expected SwitchTabMsg, got %T", msg)
	require.False(t, switchMsg.Workspace, "local pane tab bar must emit non-workspace SwitchTabMsg")
	require.Equal(t, "a2", switchMsg.SessionID)

	// Returning to single mode restores m.tabBar to rootTabBar with local group tabs.
	m.panes = newSplitLayout("a")
	_ = m.refreshWorkspaceTabs()
	require.Same(t, m.rootTabBar, m.tabBar)
	require.Equal(t, 2, m.tabBar.Count())
	require.False(t, strings.Contains(ansi.Strip(m.tabBar.View()), "Beta"))
}

func TestPaneDockRowsStableAcrossFocusAndRepeatedSizing(t *testing.T) {
	t.Parallel()
	m := newTestPaneDockModel(t)
	m.editors["a"].SetValue("same draft")
	m.editors["b"].SetValue("same draft")

	bounds := splitRect{X: 0, Y: 0, W: 58, H: 36}
	dockA1, _ := m.sizePaneDock("a", bounds, chat.SplitShellGeometry{})
	dockA2, _ := m.sizePaneDock("a", bounds, chat.SplitShellGeometry{})
	dockB, _ := m.sizePaneDock("b", bounds, chat.SplitShellGeometry{})

	// Repeated sizing must not grow editor height due to outer vs inner frame height.
	require.Equal(t, dockA1.rows, dockA2.rows)
	// Focused and unfocused panes reserve identical context strip height so rows don't shift on focus.
	require.Equal(t, dockA1.rows, dockB.rows)
}

func TestPaneDockUnfocusedGripNotHovered(t *testing.T) {
	t.Parallel()
	m := newTestPaneDockModel(t)
	m.composerGrip = grip.NewReveal(nil)
	m.composerGrip.SetHovered(true)
	m.composerGrip.SetHandleHovered(true)

	focusedSep := ansi.Strip(m.renderPaneResizeHandle("a", 40))
	unfocusedSep := ansi.Strip(m.renderPaneResizeHandle("b", 40))
	require.Contains(t, focusedSep, "─")
	require.NotContains(t, unfocusedSep, "─")
}

func TestPaneTabBarTickCleanupAndRetention(t *testing.T) {
	t.Parallel()
	m := newTestPaneDockModel(t)
	_ = m.refreshWorkspaceTabs()

	tbB := m.paneTabBar("b")
	require.NotNil(t, tbB)
	tbB.SetWidth(40)

	// Tick non-active pane tab bars without panicking.
	_, _ = m.tickPaneTabBars()

	// Stop animations cleanly.
	m.stopPaneTabBarAnimations()

	// Pruning removes tab bars whose group is no longer present.
	groupB := m.paneGroupFor("b")
	require.NotNil(t, groupB)
	delete(m.paneWorkspaces.active.groupByRoute, "b")
	delete(m.paneWorkspaces.active.groupByRoute, "b2")
	m.prunePaneTabBars(map[string]bool{"a": true, "a2": true})
	_, stillHasB := m.paneGroupTabBars[groupB]
	require.False(t, stillHasB)
}

func TestPaneTabBarSurvivesLastTabCollapse(t *testing.T) {
	t.Parallel()
	m := newTestPaneDockModel(t)
	_ = m.refreshWorkspaceTabs()

	// Capture surviving group B's bar pointer before group A collapses.
	tbB := m.paneTabBar("b")
	require.NotNil(t, tbB)

	// Collapse group A and switch focus to B (now single-pane).
	ws := m.paneWorkspaces.active
	delete(ws.groupByRoute, "a")
	delete(ws.groupByRoute, "a2")
	ws.groups = []*paneGroup{ws.groupByRoute["b"]}
	m.panes = newSplitLayout("b")
	require.NotNil(t, m.supervisor.SwitchTo("b"))
	m.editor = m.editors["b"]
	m.tabInfos = []messages.TabInfo{
		{SessionID: "b", Title: "Beta"},
		{SessionID: "b2", Title: "Beta Two"},
	}

	_ = m.refreshWorkspaceTabs()
	require.Same(t, tbB, m.tabBar, "surviving group's tab bar pointer must be preserved after last-tab collapse")
	require.Same(t, tbB, m.paneTabBar("b"))
	require.Equal(t, 2, m.tabBar.Count())
}

func TestPaneDockTopLeafDragSticksAcrossFocus(t *testing.T) {
	t.Parallel()
	m := newTestPaneDockModel(t)
	// Top/bottom split: leaf "a" on top (Y=0..18), leaf "b" on bottom (Y=19..38).
	layout, ok := newSplitLayout("a").Insert("b", "a", splitBottom)
	require.True(t, ok)
	m.panes = layout
	topBounds := splitRect{X: 0, Y: 0, W: 100, H: 18}
	bottomBounds := splitRect{X: 0, Y: 19, W: 100, H: 19}
	m.paneGeometry = splitGeometry{
		Panes: map[string]splitRect{
			"a": topBounds,
			"b": bottomBounds,
		},
	}

	dockTop, _ := m.sizePaneDock("a", topBounds, chat.SplitShellGeometry{})
	dockBottom, _ := m.sizePaneDock("b", bottomBounds, chat.SplitShellGeometry{})
	m.paneDocks["a"] = dockTop
	m.paneDocks["b"] = dockBottom

	// Drag top leaf's separator up by 3 rows (relative to top leaf's dock, not root height).
	dragY := dockTop.rows.separatorTop - 3
	require.True(t, m.applyEditorResize(dragY))

	wantManual := m.paneManualEditorHeights["a"]
	require.Greater(t, wantManual, 1, "dragging top leaf handle up should increase top leaf manual height")

	// Switch focus to bottom leaf "b" and re-size both docks.
	require.NotNil(t, m.supervisor.SwitchTo("b"))
	m.editor = m.editors["b"]
	dockTopAfter, _ := m.sizePaneDock("a", topBounds, chat.SplitShellGeometry{})
	dockBottomAfter, _ := m.sizePaneDock("b", bottomBounds, chat.SplitShellGeometry{})

	// Top leaf keeps its dragged height; bottom leaf stays at its own 1-line height.
	topEdH := dockTopAfter.rows.editorBottom - dockTopAfter.rows.editorTop
	bottomEdH := dockBottomAfter.rows.editorBottom - dockBottomAfter.rows.editorTop
	require.Equal(t, wantManual+m.editorFrame().GetVerticalFrameSize(), topEdH)
	require.Less(t, bottomEdH, topEdH)
}
