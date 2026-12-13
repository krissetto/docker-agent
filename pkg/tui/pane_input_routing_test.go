package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/page/chat"
)

func TestSplitPaneDockClickFocusAndEditorRouting(t *testing.T) {
	root := splitTestRoot(t)
	root.splitPane("second", "profile", splitRight)
	require.Equal(t, "second", root.paneFocus())

	profileDock, ok := root.paneDocks["profile"]
	require.True(t, ok)
	clickX := profileDock.column.X + 4
	clickY := profileDock.rows.editorTop + root.editorFrame().GetPaddingTop()
	root.focusedPanel = PanelContent
	root.Update(tea.MouseClickMsg{X: clickX, Y: clickY, Button: tea.MouseLeft})

	require.Equal(t, "profile", root.paneFocus())
	require.Equal(t, PanelEditor, root.focusedPanel)
}

func TestSplitPaneWheelDoesNotChangeFocus(t *testing.T) {
	root := splitTestRoot(t)
	root.splitPane("second", "profile", splitRight)
	require.Equal(t, "second", root.paneFocus())

	profileDock := root.paneDocks["profile"]
	profileShell := root.paneShells["profile"]

	// Wheel over inactive pane's transcript.
	root.Update(messages.WheelCoalescedMsg{
		X:     profileShell.TranscriptArea.X + 1,
		Y:     profileShell.TranscriptArea.Y + 1,
		Delta: -1,
	})
	require.Equal(t, "second", root.paneFocus())

	// Wheel over inactive pane's sidebar (if visible).
	if profileShell.Sidebar.Width > 0 && profileShell.Sidebar.Height > 0 {
		root.Update(messages.WheelCoalescedMsg{
			X:     profileShell.Sidebar.X + 1,
			Y:     profileShell.Sidebar.Y,
			Delta: 1,
		})
		require.Equal(t, "second", root.paneFocus())
	}

	// Wheel over inactive pane's tab bar.
	root.Update(messages.WheelCoalescedMsg{
		X:     profileDock.tabOrigin() + 1,
		Y:     profileDock.rows.tabsTop,
		Delta: 1,
	})
	require.Equal(t, "second", root.paneFocus())

	// Wheel over inactive pane's editor.
	root.Update(messages.WheelCoalescedMsg{
		X:     profileDock.column.X + 2,
		Y:     profileDock.rows.editorTop,
		Delta: 1,
	})
	require.Equal(t, "second", root.paneFocus())
}

func TestSplitPaneSidebarClickFocusesInactivePane(t *testing.T) {
	root := splitTestRoot(t)
	root.hideSidebar = false
	for _, id := range []string{"profile", "second", "third"} {
		runner := root.supervisor.GetRunner(id)
		root.createSessionComponents(id, runner.App, runner.App.Session())
		root.chatPages[id].Init()
	}
	root.chatPage, root.editor, root.sessionState = root.chatPages["profile"], root.editors["profile"], root.sessionStates["profile"]
	root.handleWindowResize(220, 40)
	root.splitPane("second", "profile", splitRight)
	require.Equal(t, "second", root.paneFocus())

	profileShell := root.paneShells["profile"]
	require.Positive(t, profileShell.Sidebar.Width)
	require.Positive(t, profileShell.Sidebar.Height)

	// Clicking inside inactive pane's sidebar focuses that pane.
	root.Update(tea.MouseClickMsg{
		X:      profileShell.Sidebar.X + 1,
		Y:      profileShell.Sidebar.Y,
		Button: tea.MouseLeft,
	})
	require.Equal(t, "profile", root.paneFocus())
}

func TestSplitCrossPaneTabDragIntoDockAndEmptyTabSpace(t *testing.T) {
	root := splitTestRoot(t)
	// First drag "third" from single-pane tab bar to split right of "profile".
	x, y := paneTabPoint(t, root, "third")
	_, bounds, _ := root.measurePanes()
	root.Update(tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft})
	root.Update(tea.MouseMotionMsg{X: bounds.X + bounds.W - 1, Y: bounds.Y + bounds.H/2, Button: tea.MouseLeft})
	root.Update(tea.MouseReleaseMsg{X: bounds.X + bounds.W - 1, Y: bounds.Y + bounds.H/2, Button: tea.MouseLeft})
	require.Equal(t, []string{"profile", "third"}, root.panes.Sessions())
	root.View()

	// Now drag "third" from its own pane's tab bar into "profile"'s empty tab space.
	thirdDock := root.paneDocks["third"]
	profileDock := root.paneDocks["profile"]
	thirdTB := root.paneTabBar("third")
	thirdTB.View()

	var dragX int
	dragY := thirdDock.rows.tabsTop
	found := false
	for cx := thirdDock.tabOrigin(); cx < thirdDock.tabOrigin()+thirdDock.tabWidth(); cx++ {
		if id, ok := thirdTB.TabBodyAt(cx-thirdDock.tabOrigin(), 0); ok && id == "third" {
			dragX = cx
			found = true
			break
		}
	}
	require.True(t, found, "third tab must be visible in third tab bar")

	dropX := profileDock.tabOrigin() + profileDock.tabWidth() - 4
	dropY := profileDock.rows.tabsTop
	root.Update(tea.MouseClickMsg{X: dragX, Y: dragY, Button: tea.MouseLeft})
	root.Update(tea.MouseMotionMsg{X: dropX, Y: dropY, Button: tea.MouseLeft})
	require.NotNil(t, root.paneGesture)
	require.Equal(t, "profile", root.paneGesture.targetPane)
	root.Update(tea.MouseReleaseMsg{X: dropX, Y: dropY, Button: tea.MouseLeft})
	require.Nil(t, root.paneGesture)
	require.Contains(t, root.paneGroupTabs("profile"), "third")
	require.Equal(t, "third", root.paneFocus())
}

func TestSplitSamePaneReorderVsEdgeSplit(t *testing.T) {
	root := splitTestRoot(t)
	root.splitPane("second", "profile", splitRight)
	// Reorder the unfocused pane's two tabs; the focused group must not receive their indices.
	require.Equal(t, "second", root.paneFocus())
	root.View()

	profileDock := root.paneDocks["profile"]
	profileTB := root.paneTabBar("profile")
	profileTB.View()

	var startX, endX int
	for x := profileDock.tabOrigin(); x < profileDock.tabOrigin()+profileDock.tabWidth(); x++ {
		if id, ok := profileTB.TabBodyAt(x-profileDock.tabOrigin(), 0); ok {
			if id == "profile" && startX == 0 {
				startX = x
			}
			if id == "third" {
				endX = x
			}
		}
	}
	require.NotZero(t, startX)
	require.NotZero(t, endX)

	// Horizontal drag within the same tab bar enters reorder mode, not split.
	root.Update(tea.MouseClickMsg{X: startX, Y: profileDock.rows.tabsTop, Button: tea.MouseLeft})
	root.Update(tea.MouseMotionMsg{X: endX, Y: profileDock.rows.tabsTop, Button: tea.MouseLeft})
	require.NotNil(t, root.paneGesture)
	require.True(t, root.paneGesture.reorder)
	require.Empty(t, root.paneGesture.targetPane)
	_, cmd := root.Update(tea.MouseReleaseMsg{X: endX, Y: profileDock.rows.tabsTop, Button: tea.MouseLeft})
	for _, msg := range collectMsgs(cmd) {
		if reorder, ok := msg.(messages.ReorderTabMsg); ok {
			root.Update(reorder)
		}
	}
	require.Equal(t, []string{"third", "profile"}, root.paneGroupTabs("profile"))
	require.Equal(t, []string{"second"}, root.paneGroupTabs("second"))
	require.Nil(t, root.paneGesture)
	require.Len(t, root.panes.Sessions(), 2)
}

func TestSidebarResizeRetainsPointerAcrossPaneDock(t *testing.T) {
	root := splitTestRoot(t)
	settings := messages.LayoutSettings{SidebarPosition: messages.SidebarRight}
	useVisibleGeometryChatPage(t, root, settings)
	root.handleWindowResize(300, 45)
	root.splitPane("second", "profile", splitRight)
	h := root.paneShells["profile"].SidebarHandle
	require.Greater(t, h.Height, 1)
	other := root.chatPages["second"].GetSidebarSettings()
	root.Update(tea.MouseClickMsg{X: h.X, Y: h.Y + 1, Button: tea.MouseLeft})
	require.Equal(t, "profile", root.paneFocus())
	require.True(t, chat.SidebarPointerCaptured(root.chatPage))
	d := root.paneDocks["second"]
	x, y := d.column.X+4, d.rows.editorTop
	root.Update(tea.MouseMotionMsg{X: x, Y: y, Button: tea.MouseLeft})
	root.Update(tea.MouseReleaseMsg{X: x, Y: y, Button: tea.MouseLeft})
	require.False(t, chat.SidebarPointerCaptured(root.chatPage))
	require.True(t, root.chatPage.GetSidebarSettings().Collapsed)
	require.Equal(t, other, root.chatPages["second"].GetSidebarSettings())
}
