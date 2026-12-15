package tui

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/subagent"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

func TestPaneFocusChangeSkipsContextBarAnimationButSamePaneTabSwitchAnimates(t *testing.T) {
	root := splitTestRoot(t)
	root.handleWindowResize(120, 40)

	// Split "second" into a second pane; "third" stays in the same pane group as "profile".
	root.splitPane("second", "profile", splitRight)
	root.handleSwitchTab("profile")

	// Seed distinct known context usage for all three sessions.
	for id, used := range map[string]int64{"profile": 20, "second": 80, "third": 50} {
		agent := root.sessionStates[id].CurrentAgentName()
		root.storeContextUsage(id, agent, runtime.Usage{ContextLength: used, ContextLimit: 100})
		root.setContextUsageReady(id, agent, true)
	}
	root.syncContextBar()
	root.contextBar.Cancel()
	root.contextBar.SetContextUsageDirect(20, 100)

	// Changing pane focus from "profile" -> "second" must snap without animating
	// either the context bar or composer height.
	root.editorHeight = 5
	require.True(t, root.isPaneFocusChange("profile", "second"))
	root.handleSwitchTab("second")
	require.False(t, root.editorHeightMotion.Running(), "pane focus change must not start composer height animation")
	require.Contains(t, root.contextBar.View(), "Context 80%", "pane focus change snaps context bar directly")

	// Return to "profile" (pane focus change) -> snaps directly back to 20%.
	root.handleSwitchTab("profile")
	require.Contains(t, root.contextBar.View(), "Context 20%", "pane focus return snaps context bar directly")

	// Switching tabs within the same pane ("profile" -> "third") keeps the animation.
	require.False(t, root.isPaneFocusChange("profile", "third"))
	root.handleSwitchTab("third")
	require.NotContains(t, root.contextBar.View(), "Context 50%", "same-pane tab switch animates context bar from displayed position")
}

func TestHiddenTabRoutedEventsPreserveViewCache(t *testing.T) {
	root := splitTestRoot(t)
	root.handleWindowResize(120, 40)
	root.splitPane("second", "profile", splitRight)
	root.handleSwitchTab("profile")

	// "third" is a hidden tab in the background.
	require.False(t, root.paneVisible("third"))

	// Prime the view cache.
	_ = root.View()
	require.True(t, root.viewCacheValid)

	tree := subagent.Snapshot{
		Root: subagent.SessionRootID("third"),
		Nodes: []subagent.NodeSnapshot{{
			Node: subagent.Node{ID: subagent.SessionRootID("third"), Agent: "root", SessionID: "third", State: subagent.NodeIdle},
		}},
	}
	events := []runtime.Event{
		&runtime.AgentChoiceEvent{Content: "stream chunk"},
		&runtime.AgentChoiceReasoningEvent{Content: "thinking chunk"},
		&runtime.TokenUsageEvent{Usage: &runtime.Usage{InputTokens: 10, OutputTokens: 5, ContextLength: 15, ContextLimit: 100}},
		&runtime.SubagentTreeEvent{Snapshot: tree},
	}

	for _, ev := range events {
		root.Update(messages.RoutedMsg{
			SessionID: "third",
			Inner:     messages.SessionRuntimeEventMsg{Event: ev},
		})
		require.True(t, root.viewCacheValid, "hidden-tab %T should not invalidate cached frame", ev)
	}
}
