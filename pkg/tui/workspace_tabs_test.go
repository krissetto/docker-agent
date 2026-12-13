package tui

import (
	"math"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/messages"
)

func TestWorkspaceTabsLocalGroupSelectionPreservesOtherPaneAndRatio(t *testing.T) {
	root := splitTestRoot(t)
	root.editor.SetValue("first draft")
	root.splitPane("second", "profile", splitRight)
	root.editor.SetValue("second draft")
	root.handleSwitchTab("profile")
	d := root.paneGeometry.Dividers[0]
	root.handlePaneAction(messages.PaneActionMsg{Action: "resize", DividerID: d.ID})
	root.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	root.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	ratio := math.Float64bits(root.panes.root.ratio)

	// Group 1 has ["profile", "third"], Group 2 has ["second"].
	require.Equal(t, []string{"profile", "third"}, root.paneGroupTabs("profile"))
	require.Equal(t, []string{"second"}, root.paneGroupTabs("second"))

	// Selecting hidden "third" replaces only Group 1's leaf and keeps the divider ratio.
	root.Update(messages.SwitchTabMsg{SessionID: "third"})
	require.Equal(t, []string{"third", "second"}, root.panes.Sessions())
	require.Equal(t, ratio, math.Float64bits(root.panes.root.ratio))

	// Switching back to "profile" restores its leaf and draft.
	root.Update(messages.SwitchTabMsg{SessionID: "profile"})
	require.Equal(t, "profile", root.paneFocus())
	require.Equal(t, "first draft", root.editor.Value())
	require.Equal(t, []string{"profile", "second"}, root.panes.Sessions())
	require.Equal(t, ratio, math.Float64bits(root.panes.root.ratio))

	root.handleSwitchTab("second")
	require.Equal(t, "second", root.paneFocus())
	require.Equal(t, "second draft", root.editor.Value())
	requireWorkspaceMembership(t, root)
}

func TestWorkspaceMoveTabBetweenGroupsKeepsLiveOwnersAndCollapsesLast(t *testing.T) {
	root := splitTestRoot(t)
	root.splitPane("second", "profile", splitRight)
	root.handleSwitchTab("second")
	root.editor.SetValue("live exact draft")
	runner, page, ed := root.supervisor.GetRunner("second"), root.chatPages["second"], root.editors["second"]
	generation, _ := root.supervisor.RouteGeneration("second")

	// Move sole tab "second" into "profile"'s group -> collapses split and preserves live owners.
	root.movePaneTab("second", "profile", 1)
	require.Equal(t, "second", root.paneFocus())
	require.Equal(t, []string{"second"}, root.panes.Sessions())
	require.Equal(t, []string{"profile", "second", "third"}, root.paneGroupTabs("second"))
	require.Equal(t, "live exact draft", root.editor.Value())
	require.Same(t, runner, root.supervisor.GetRunner("second"))
	require.Same(t, page, root.chatPages["second"])
	require.Same(t, ed, root.editors["second"])
	now, _ := root.supervisor.RouteGeneration("second")
	require.Equal(t, generation, now)
	require.Equal(t, 3, root.supervisor.Count())
	require.Len(t, root.paneGeometry.Panes, 1)
	require.Zero(t, root.paneHeaderHeight(), "lone remaining pane fills without split chrome")
	requireWorkspaceMembership(t, root)
}

func TestWorkspaceSplitHiddenAndSelectedFromNonTarget(t *testing.T) {
	t.Run("split hidden tab beside non-target", func(t *testing.T) {
		root := splitTestRoot(t)
		root.splitPane("second", "profile", splitRight)
		// Group 1: ["profile", "third"] (selected: "profile"), Group 2: ["second"]
		root.splitPane("third", "second", splitBottom)
		require.Equal(t, []string{"profile"}, root.paneGroupTabs("profile"))
		require.Equal(t, []string{"second"}, root.paneGroupTabs("second"))
		require.Equal(t, []string{"third"}, root.paneGroupTabs("third"))
		require.Len(t, root.panes.Sessions(), 3)
		requireWorkspaceMembership(t, root)
	})

	t.Run("split selected tab with hidden tabs beside non-target", func(t *testing.T) {
		root := splitTestRoot(t)
		root.splitPane("second", "profile", splitRight)
		root.editors["profile"].SetValue("profile draft")
		// Group 1: ["profile", "third"] (selected: "profile"), Group 2: ["second"]
		root.splitPane("profile", "second", splitBottom)
		require.Equal(t, []string{"third"}, root.paneGroupTabs("third"))
		require.Equal(t, []string{"second"}, root.paneGroupTabs("second"))
		require.Equal(t, []string{"profile"}, root.paneGroupTabs("profile"))
		require.Equal(t, "profile", root.paneFocus())
		require.Equal(t, "profile draft", root.editor.Value())
		require.Len(t, root.panes.Sessions(), 3)
		requireWorkspaceMembership(t, root)
	})
}

func TestWorkspaceCloseSoleTabOfPaneCollapsesSplit(t *testing.T) {
	root := splitTestRoot(t)
	root.splitPane("second", "profile", splitRight)
	root.splitPane("third", "profile", splitBottom)
	root.handleSwitchTab("second")
	root.focusedPanel = PanelContent
	_, cmd := root.Update(tea.KeyPressMsg{Code: 'w', Mod: tea.ModCtrl})
	closeMsg, ok := firstOfType[messages.CloseTabMsg](collectMsgs(cmd))
	require.True(t, ok)
	require.Equal(t, "second", closeMsg.SessionID)
	root.Update(closeMsg)
	require.Nil(t, root.supervisor.GetRunner("second"))
	require.NotNil(t, root.supervisor.GetRunner("profile"))
	require.NotNil(t, root.supervisor.GetRunner("third"))
	require.Len(t, root.panes.Sessions(), 2)
	requireWorkspaceMembership(t, root)
}

func TestWorkspaceGroupReorderKeepsMembershipAndFocus(t *testing.T) {
	root := splitTestRoot(t)
	root.splitPane("second", "profile", splitRight)
	root.handleSwitchTab("profile")
	before := root.panes
	// Focused group is ["profile", "third"]. Reorder 0 -> 1.
	root.Update(messages.ReorderTabMsg{FromIdx: 0, ToIdx: 1})
	require.Equal(t, []string{"third", "profile"}, root.paneGroupTabs("profile"))
	require.Equal(t, before, root.panes)
	require.Equal(t, "profile", root.paneFocus())
	tabs, active := root.supervisor.GetTabs()
	root.Update(messages.TabsUpdatedMsg{Tabs: tabs, ActiveIdx: active})
	require.Equal(t, []string{"third", "profile"}, root.paneGroupTabs("profile"), "supervisor refresh cannot undo group reorder")
	requireWorkspaceMembership(t, root)
}

func TestWorkspaceFormerAnchorStabilityInGroup(t *testing.T) {
	root := splitTestRoot(t)
	root.splitPane("second", "profile", splitRight)
	// Move former anchor "profile" to "second"'s group; "third" becomes selected in group 1.
	root.movePaneTab("profile", "second", 0)
	require.Equal(t, []string{"third"}, root.paneGroupTabs("third"))
	require.Equal(t, []string{"profile", "second"}, root.paneGroupTabs("profile"))
	require.Equal(t, []string{"third", "profile"}, root.panes.Sessions())
	requireWorkspaceMembership(t, root)

	// Closing "profile" selects "second" in group 2 and updates anchor cleanly.
	root.closeTab("profile")
	require.Equal(t, []string{"third", "second"}, root.panes.Sessions())
	require.NotEqual(t, "profile", root.paneWorkspaces.active.anchor)
	requireWorkspaceMembership(t, root)
}

func TestWorkspaceSinglePaneMergesAllGroupsWithoutLoss(t *testing.T) {
	root := splitTestRoot(t)
	root.splitPane("second", "profile", splitRight)
	root.splitPane("third", "profile", splitBottom)
	root.singlePane()
	require.Len(t, root.panes.Sessions(), 1)
	require.Len(t, root.paneWorkspaces.members(root.paneWorkspaces.active), 3)
	require.ElementsMatch(t, []string{"profile", "second", "third"}, root.paneGroupTabs(root.paneFocus()))
	root.handlePaneAction(messages.PaneActionMsg{Action: "focus", Source: "second"})
	require.Equal(t, []string{"second"}, root.panes.Sessions())
	requireWorkspaceMembership(t, root)
}
