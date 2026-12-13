package tui

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tui/components/completion"
)

func TestCompletionCannotEscapeItsPane(t *testing.T) {
	root := splitTestRoot(t)
	root.splitPane("second", "profile", splitBottom)
	root.handleWindowResize(140, 30)
	root.editor.SetValue("second draft")
	items := make([]completion.Item, 12)
	for i := range items {
		items[i] = completion.Item{Label: "candidate " + strconv.Itoa(i)}
	}
	open := completion.OpenMsg{Items: items}
	root.Update(open)
	layers := root.completionLayers()
	require.Len(t, layers, 1)
	bottom := root.paneGeometry.Panes["second"]
	require.GreaterOrEqual(t, layers[0].GetY(), bottom.Y)
	require.LessOrEqual(t, layers[0].GetY()+layers[0].Height(), root.paneDocks["second"].rows.bannerTop)

	// A delayed result cannot resurrect a popup in a different composer, or
	// when returning to the same composer after its completion was canceled.
	delayed := root.scopeCompletionCommand(func() tea.Msg { return open })
	root.handleSwitchTab("profile")
	require.False(t, root.completions.Open())
	root.Update(delayed())
	require.False(t, root.completions.Open())
	root.handleSwitchTab("second")
	root.Update(delayed())
	require.False(t, root.completions.Open())
	require.Equal(t, "second draft", root.editor.Value())
}

func TestPaneComposerDropKeepsOtherDraftAndKeyboardLocal(t *testing.T) {
	root := splitTestRoot(t)
	root.editors["profile"].SetValue("LEFT-DRAFT")
	root.editors["second"].SetValue("RIGHT-DRAFT")
	root.editors["third"].SetValue("MOVED-DRAFT")
	root.splitPane("second", "profile", splitBottom)
	root.View()
	left, right := root.paneDocks["profile"], root.paneDocks["second"]
	bar := root.paneTabBar("profile")
	fromX := -1
	for x := range left.tabWidth() {
		if id, hit := bar.TabBodyAt(x, 0); hit && id == "third" {
			fromX = left.tabOrigin() + x
			break
		}
	}
	require.GreaterOrEqual(t, fromX, 0)
	x, y := right.column.X+4, right.rows.editorTop+1
	program := startPaneProgram(t, root)
	program.Send(tea.MouseClickMsg{X: fromX, Y: left.rows.tabsTop, Button: tea.MouseLeft})
	program.Send(tea.MouseMotionMsg{X: x, Y: y, Button: tea.MouseLeft})
	program.Send(tea.MouseReleaseMsg{X: x, Y: y, Button: tea.MouseLeft})
	after := queryPaneProgram(t, program)
	require.Equal(t, []string{"profile", "third"}, after.panes)
	require.Equal(t, "third", after.focus)
	require.Equal(t, "MOVED-DRAFT", after.draft)
	require.Contains(t, after.content, "LEFT-DRAFT")
	require.NotContains(t, after.content, "RIGHT-DRAFT")
	program.Send(tea.KeyPressMsg{Code: 'n', Mod: tea.ModCtrl})
	require.Eventually(t, func() bool {
		s := queryPaneProgram(t, program)
		return s.focus == "second" && slices.Equal(s.panes, []string{"profile", "second"}) && s.draft == "RIGHT-DRAFT"
	}, time.Second, time.Millisecond)
}

func TestPaneContextRowsShowEachVisibleSession(t *testing.T) {
	root := splitTestRoot(t)
	root.splitPane("second", "profile", splitBottom)
	root.sessionStates["profile"].SetCurrentAgentName("root")
	root.sessionStates["second"].SetCurrentAgentName("root")
	for id, pct := range map[string]int64{"profile": 30, "second": 65} {
		root.storeContextUsage(id, "root", runtime.Usage{ContextLength: pct, ContextLimit: 100})
		root.setContextUsageReady(id, "root", true)
	}
	root.contextBar.SetContextUsageDirect(65, 100)
	frame := strings.Split(root.composePanes(), "\n")
	require.Contains(t, frame[root.paneDocks["profile"].rows.editorBottom], "Context 30%")
	require.Contains(t, frame[root.paneDocks["second"].rows.editorBottom], "Context 65%")
}
