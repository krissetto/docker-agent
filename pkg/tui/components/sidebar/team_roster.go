package sidebar

import (
	"cmp"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

type teamRosterRow struct {
	name string
	part int
}

func (m *model) teamSummary(width int) string {
	glyph := "›"
	if m.teamExpanded {
		glyph = "⌄"
	}
	if width <= 1 {
		return styles.MutedStyle.Render(glyph)
	}
	label := ansi.Truncate("Team", width-2, "…")
	return m.hoverText(styles.MutedStyle.Render(label+strings.Repeat(" ", width-ansi.StringWidth(label)-1)+glyph), "team-summary")
}

func (m *model) teammateLines(agent runtime.AgentDetails, width int) []string {
	indent := min(2, max(0, width-1))
	width -= indent
	pad := strings.Repeat(" ", indent)
	lines := []string{pad + agentIdentity(agent.Name, width)}
	spans := agentModelSpans(agentModelInfo(cmp.Or(agent.ModelID, agent.Model), agent.Provider, agent.ModelName, width), agent, width)
	if len(spans) == 0 {
		return lines
	}
	return append(lines, pad+m.formatModelRow(spans, 0, false), pad+m.formatModelRow(spans, 1, false))
}

const teamSaveLabel = "Save changes"

func (m *model) SetTeamSaveRevision(revision string) {
	if m.teamSaveRevision != revision {
		m.teamSaveRevision = revision
		m.invalidateCache()
	}
}

func (m *model) teamSaveButton(width int) string {
	label := ansi.Truncate(teamSaveLabel, width, "…")
	return strings.Repeat(" ", max(0, width-ansi.StringWidth(label))) + m.hoverText(styles.MutedStyle.Render(label), "team-save")
}

func (m *model) teamSaveClick(col, width int) (ClickResult, string) {
	if col >= max(0, width-len(teamSaveLabel)) && col < width {
		return ClickSaveTeam, m.teamSaveRevision
	}
	return ClickNone, ""
}
