package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/page/chat"
)

func requireWorkspaceMembership(t *testing.T, root *appModel) {
	t.Helper()
	seen := make(map[*paneWorkspace]bool)
	for id, owner := range root.paneWorkspaces.byRoute {
		require.Contains(t, root.paneWorkspaces.members(owner), id, "route %s missing from its workspace", id)
		if owner.groupByRoute != nil {
			g := owner.groupByRoute[id]
			require.NotNil(t, g, "route %s missing from groupByRoute", id)
			require.Contains(t, g.tabs, id, "route %s missing from group tabs", id)
		}
		if seen[owner] {
			continue
		}
		seen[owner] = true
		for _, route := range owner.layout.Sessions() {
			require.Same(t, owner, root.paneWorkspaces.byRoute[route], "duplicate route %s", route)
		}
		for _, g := range owner.groups {
			require.NotEmpty(t, g.tabs)
			require.Contains(t, g.tabs, g.selected)
			require.True(t, owner.layout.Contains(g.selected), "group selected %s not in layout", g.selected)
		}
	}
	if root.paneWorkspaces.active != nil {
		require.Same(t, root.panes.root, root.paneWorkspaces.active.layout.root)
	}
}

func TestPaneGroupSelectionReplacesOnlyItsLeaf(t *testing.T) {
	root := splitTestRoot(t)
	root.editor.SetValue("first draft λ")
	root.splitPane("second", "profile", splitRight)
	root.editor.SetValue("second draft 界")
	d := root.paneGeometry.Dividers[0]
	root.handlePaneAction(messages.PaneActionMsg{Action: "resize", DividerID: d.ID})
	root.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	root.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	settings := chat.SidebarSettings{Collapsed: true, PreferredWidth: 37}
	root.chatPage.SetSidebarSettings(settings)
	pages, editors := root.chatPages["second"], root.editors["second"]

	// All tabs start in one group; splitting "second" leaves ["profile", "third"] in group 1
	// and ["second"] in group 2. Selecting hidden "third" replaces only group 1's leaf.
	root.handleSwitchTab("third")
	require.Equal(t, []string{"third", "second"}, root.panes.Sessions())
	require.Equal(t, []string{"profile", "third"}, root.paneGroupTabs("third"))
	require.Equal(t, []string{"second"}, root.paneGroupTabs("second"))
	root.editor.SetValue("third draft")
	root.Update(messages.RoutedMsg{SessionID: "second", Inner: runtime.StreamStarted("second", "root")})
	root.Update(messages.RoutedMsg{SessionID: "second", Inner: runtime.AgentChoice("root", "second", "workspace background update")})

	// Selecting hidden "profile" replaces only group 1's leaf ("third" -> "profile").
	root.handleSwitchTab("profile")
	require.Equal(t, "profile", root.paneFocus())
	require.Equal(t, []string{"profile", "second"}, root.panes.Sessions())
	require.Equal(t, "first draft λ", root.editor.Value())

	root.handleSwitchTab("second")
	require.Equal(t, settings, root.chatPage.GetSidebarSettings())
	require.Equal(t, "second draft 界", root.editor.Value())
	require.Same(t, pages, root.chatPages["second"])
	require.Same(t, editors, root.editors["second"])
	require.Contains(t, root.View().Content, "workspace background update")

	root.handleSwitchTab("third")
	require.Equal(t, "third draft", root.editor.Value())
	require.Equal(t, []string{"third", "second"}, root.panes.Sessions())
	requireWorkspaceMembership(t, root)
}

func TestPaneGroupSpawnJoinsFocusedGroup(t *testing.T) {
	root := newSpawnTestModel(t, &spySpawner{})
	t.Cleanup(root.cleanupManagedResources)
	root.handleSpawnSession(t.TempDir())
	first := root.paneFocus()
	root.handleSpawnSession(t.TempDir())
	second := root.paneFocus()
	root.handleWindowResize(120, 40)
	root.splitPane(first, second, splitRight)
	require.Len(t, root.panes.Sessions(), 2)

	root.handleSpawnSession(t.TempDir())
	third := root.paneFocus()
	require.Len(t, root.panes.Sessions(), 2)
	require.Contains(t, root.panes.Sessions(), second)
	require.Contains(t, root.panes.Sessions(), third)
	require.Equal(t, []string{first, third}, root.paneGroupTabs(third))
	requireWorkspaceMembership(t, root)
}

func TestPaneGroupMoveTabAndCollapseSplit(t *testing.T) {
	root := splitTestRoot(t)
	root.splitPane("second", "profile", splitRight)
	require.Equal(t, []string{"profile", "third"}, root.paneGroupTabs("profile"))
	require.Equal(t, []string{"second"}, root.paneGroupTabs("second"))

	// Reorder within group.
	root.movePaneTab("third", "profile", 0)
	require.Equal(t, []string{"third", "profile"}, root.paneGroupTabs("profile"))

	// Move "third" to second's group; profile stays in its group.
	root.movePaneTab("third", "second", 1)
	require.Equal(t, []string{"profile"}, root.paneGroupTabs("profile"))
	require.Equal(t, []string{"second", "third"}, root.paneGroupTabs("second"))
	require.Equal(t, []string{"profile", "third"}, root.panes.Sessions())
	requireWorkspaceMembership(t, root)

	// Move last tab ("profile") out of its group into second's group -> collapses split!
	root.movePaneTab("profile", "third", 0)
	require.Equal(t, []string{"profile"}, root.panes.Sessions())
	require.Equal(t, []string{"profile", "second", "third"}, root.paneGroupTabs("profile"))
	requireWorkspaceMembership(t, root)
}

func TestPaneGroupSplitWithHiddenTabsLeavesHiddenBehind(t *testing.T) {
	root := splitTestRoot(t)
	root.splitPane("second", "profile", splitRight)
	require.Equal(t, []string{"profile", "third"}, root.paneGroupTabs("profile"))
	require.Equal(t, []string{"second"}, root.paneGroupTabs("second"))

	// Split selected "profile" beside "second": "third" stays in old group, "profile" gets its own group.
	root.splitPane("profile", "second", splitBottom)
	require.Equal(t, []string{"third"}, root.paneGroupTabs("third"))
	require.Equal(t, []string{"second"}, root.paneGroupTabs("second"))
	require.Equal(t, []string{"profile"}, root.paneGroupTabs("profile"))
	require.Len(t, root.panes.Sessions(), 3)
	requireWorkspaceMembership(t, root)
}

func TestPaneGroupRemoveAndSingleMergeWithoutLoss(t *testing.T) {
	root := splitTestRoot(t)
	root.splitPane("second", "profile", splitRight)
	require.Equal(t, []string{"profile", "third"}, root.paneGroupTabs("profile"))
	require.Equal(t, []string{"second"}, root.paneGroupTabs("second"))

	// Remove "second"'s pane: its group merges into "profile"'s group without losing any tab.
	root.removePane("second")
	require.Equal(t, []string{"profile"}, root.panes.Sessions())
	require.ElementsMatch(t, []string{"profile", "third", "second"}, root.paneGroupTabs("profile"))
	requireWorkspaceMembership(t, root)

	// Split again and call singlePane: all tabs merge into focused group without loss.
	root.splitPane("second", "profile", splitRight)
	root.singlePane()
	require.Equal(t, []string{"second"}, root.panes.Sessions())
	require.ElementsMatch(t, []string{"profile", "second", "third"}, root.paneGroupTabs("second"))
	require.Equal(t, 3, root.supervisor.Count())
	requireWorkspaceMembership(t, root)
}

func TestPaneGroupCloseHiddenAndVisibleTabs(t *testing.T) {
	root := splitTestRoot(t)
	root.splitPane("second", "profile", splitRight)
	require.Equal(t, []string{"profile", "second"}, root.panes.Sessions())
	require.Equal(t, []string{"profile", "third"}, root.paneGroupTabs("profile"))

	// Close hidden tab "third": layout stays 2 panes.
	root.closeTab("third")
	require.Equal(t, []string{"profile", "second"}, root.panes.Sessions())
	require.NotContains(t, root.paneWorkspaces.byRoute, "third")
	requireWorkspaceMembership(t, root)

	// Close sole tab "second" in its group: collapses split to ["profile"].
	root.closeTab("second")
	require.Equal(t, []string{"profile"}, root.panes.Sessions())
	require.Len(t, root.paneWorkspaces.byRoute, 1)
	requireWorkspaceMembership(t, root)
}

func TestPaneGroupRouteReplacementKeepsGeometryAndUniqueMembership(t *testing.T) {
	root := splitTestRoot(t)
	root.splitPane("second", "profile", splitRight)
	root.handleSwitchTab("third")
	root.replacePaneWorkspaceRoute("second", "third")
	require.Equal(t, []string{"profile", "third"}, root.panes.Sessions())
	require.NotContains(t, root.paneWorkspaces.byRoute, "second")
	requireWorkspaceMembership(t, root)
}

func TestPaneGroupTabsFallbackBeforeHydration(t *testing.T) {
	m := &appModel{
		tabInfos: []messages.TabInfo{
			{SessionID: "a"},
			{SessionID: "b"},
		},
	}
	require.Equal(t, []string{"a", "b"}, m.paneGroupTabs("a"))
	require.Equal(t, []string{"a", "b"}, m.paneGroupTabs(""))
}

func TestPaneGroupFourTabSelfAndNonTargetSplitLeavesHiddenInOriginalGroup(t *testing.T) {
	root := newSpawnTestModel(t, &spySpawner{})
	t.Cleanup(root.cleanupManagedResources)
	a := root.paneFocus()
	root.handleSpawnSession(t.TempDir())
	b := root.paneFocus()
	root.handleSpawnSession(t.TempDir())
	c := root.paneFocus()
	root.handleSpawnSession(t.TempDir())
	d := root.paneFocus()
	root.handleWindowResize(160, 50)

	// All 4 tabs start in one group: [a, b, c, d]. Select a.
	root.handleSwitchTab(a)
	require.Equal(t, []string{a, b, c, d}, root.paneGroupTabs(a))

	// Self-edge split of selected "a": "a" moves alone into new group; [b, c, d] stay in original group with "b" selected.
	root.splitPane(a, a, splitRight)
	require.Equal(t, []string{a}, root.paneGroupTabs(a))
	require.Equal(t, []string{b, c, d}, root.paneGroupTabs(b))
	require.Equal(t, []string{b, a}, root.panes.Sessions())
	requireWorkspaceMembership(t, root)

	// Non-target split of selected "b" (which has hidden siblings c, d) beside "a":
	// "b" moves alone into new group; [c, d] stay in original group with "c" selected.
	root.splitPane(b, a, splitBottom)
	require.Equal(t, []string{a}, root.paneGroupTabs(a))
	require.Equal(t, []string{b}, root.paneGroupTabs(b))
	require.Equal(t, []string{c, d}, root.paneGroupTabs(c))
	require.Equal(t, []string{c, a, b}, root.panes.Sessions())
	requireWorkspaceMembership(t, root)
}

func TestPaneGroupMovePendingSourceAndReplacementHydration(t *testing.T) {
	t.Run("cold source success and cancel", func(t *testing.T) {
		for _, cancel := range []bool{false, true} {
			root, _ := coldPaneRoot(t)
			root.splitPane("second", "profile", splitRight)
			// Group 1: ["profile", "third", "cold"], Group 2: ["second"]
			beforeGroups1 := root.paneGroupTabs("profile")
			beforeGroups2 := root.paneGroupTabs("second")
			cmd := root.movePaneTab("cold", "second", 1)
			require.NotNil(t, cmd)
			require.NotNil(t, root.paneHydration)
			require.Equal(t, "second", root.paneHydration.moveTarget)
			// Group membership must not mutate before hydration completes.
			require.Equal(t, beforeGroups1, root.paneGroupTabs("profile"))
			require.Equal(t, beforeGroups2, root.paneGroupTabs("second"))
			if cancel {
				root.cancelPaneGesture()
				for _, msg := range collectMsgs(cmd) {
					if hydrated, ok := msg.(paneHydratedMsg); ok {
						root.finishPaneHydration(hydrated)
					}
				}
				require.Equal(t, beforeGroups1, root.paneGroupTabs("profile"))
				require.Equal(t, beforeGroups2, root.paneGroupTabs("second"))
				require.Nil(t, root.chatPages["cold"])
			} else {
				for _, msg := range collectMsgs(cmd) {
					if hydrated, ok := msg.(paneHydratedMsg); ok {
						root.finishPaneHydration(hydrated)
					}
				}
				require.NotNil(t, root.chatPages["cold"])
				require.Equal(t, []string{"second", "cold"}, root.paneGroupTabs("cold"))
				require.Equal(t, []string{"profile", "third"}, root.paneGroupTabs("profile"))
				require.Equal(t, []string{"profile", "cold"}, root.panes.Sessions(), "committed as group move, not a 3rd split")
				requireWorkspaceMembership(t, root)
			}
		}
	})

	t.Run("cold replacement when moving selected source away", func(t *testing.T) {
		for _, cancel := range []bool{false, true} {
			root, _ := coldPaneRoot(t)
			root.splitPane("second", "profile", splitRight)
			root.splitPane("third", "second", splitBottom)
			// Group 1: ["profile", "cold"] (selected: "profile"), Group 2: ["second"], Group 3: ["third"]
			require.Equal(t, []string{"profile", "cold"}, root.paneGroupTabs("profile"))
			require.Nil(t, root.chatPages["cold"])
			cmd := root.movePaneTab("profile", "second", 1)
			require.NotNil(t, cmd)
			require.NotNil(t, root.paneHydration)
			require.Equal(t, "cold", root.paneHydration.source)
			require.Equal(t, "profile", root.paneHydration.destination)
			require.Equal(t, "second", root.paneHydration.moveTarget)
			// Nothing mutated before hydration completes.
			require.Equal(t, []string{"profile", "cold"}, root.paneGroupTabs("profile"))
			require.Equal(t, []string{"second"}, root.paneGroupTabs("second"))
			if cancel {
				root.cancelPaneGesture()
				for _, msg := range collectMsgs(cmd) {
					if hydrated, ok := msg.(paneHydratedMsg); ok {
						root.finishPaneHydration(hydrated)
					}
				}
				require.Equal(t, []string{"profile", "cold"}, root.paneGroupTabs("profile"))
				require.Nil(t, root.chatPages["cold"])
			} else {
				for _, msg := range collectMsgs(cmd) {
					if hydrated, ok := msg.(paneHydratedMsg); ok {
						root.finishPaneHydration(hydrated)
					}
				}
				require.NotNil(t, root.chatPages["cold"])
				require.Equal(t, []string{"cold"}, root.paneGroupTabs("cold"))
				require.Equal(t, []string{"second", "profile"}, root.paneGroupTabs("profile"))
				require.Equal(t, []string{"cold", "profile", "third"}, root.panes.Sessions())
				requireWorkspaceMembership(t, root)
			}
		}
	})
}
