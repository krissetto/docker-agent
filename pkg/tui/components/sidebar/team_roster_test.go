package sidebar

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
)

func TestTeamRosterDisclosure(t *testing.T) {
	m := newVisibilityTestSidebar(t).model
	m.SetTeamInfo([]runtime.AgentDetails{{Name: "root", Model: "primary"}, {Name: "worker", ModelID: "id", ModelName: "Worker model", Provider: "provider", Thinking: "high"}})
	m.SetSize(60, 36)
	m.View()
	x := m.layoutCfg.PaddingLeft
	require.GreaterOrEqual(t, m.teamHeader, 0)
	m.SetTeamSaveRevision("r2")
	m.ReconcileLayout()
	m.CancelPresentation()
	require.NotContains(t, ansi.Strip(m.View()), teamSaveLabel)
	require.Empty(t, m.teamRows)
	control, ok := m.treeControlAt(x, m.teamHeader)
	require.True(t, ok)
	require.True(t, control.team)
	m.toggleTreeControl(control)
	m.CancelPresentation()
	view := ansi.Strip(m.View())
	require.Contains(t, view, "Worker model")
	require.Contains(t, view, "provider (high)")
	require.Len(t, m.teamRows, 3)
	width := m.contentWidth(m.cachedNeedsScrollbar)
	require.Equal(t, teamSaveLabel, ansi.Strip(m.teamSaveButton(len(teamSaveLabel))))
	require.Contains(t, view, strings.Repeat(" ", width-len(teamSaveLabel))+teamSaveLabel)
	for col := range width {
		action, revision := m.HandleClickType(x+col, m.teamSaveRow)
		if col < width-len(teamSaveLabel) {
			require.Equal(t, ClickNone, action)
		} else {
			require.Equal(t, ClickSaveTeam, action)
			require.Equal(t, "r2", revision)
		}
	}
	m.SetTeamSaveRevision("")
	m.ReconcileLayout()
	m.CancelPresentation()
	require.NotContains(t, ansi.Strip(m.View()), teamSaveLabel)
	for y, member := range m.teamRows {
		require.Equal(t, "worker", member.name)
		require.True(t, strings.HasPrefix(ansi.Strip(m.cachedLines[y]), "  "+[]string{"worker", "Worker model", "provider"}[member.part]), "teammate line %d starts two columns inside Team", member.part)
		action, name := m.HandleClickType(x, y)
		require.Equal(t, ClickTeamMember, action)
		require.Equal(t, "worker", name)
	}
	require.Equal(t, 1, strings.Count(view, "worker"))
	require.Equal(t, "root", m.activeAgentName())
	m.sessionState.SetCurrentAgentName("worker")
	m.ReconcileLayout()
	m.View()
	require.True(t, m.teamExpanded)
	for _, member := range m.teamRows {
		require.Equal(t, "root", member.name)
	}
	m.toggleTreeControl(control)
	m.CancelPresentation()
	m.View()
	require.Empty(t, m.teamRows)
}
