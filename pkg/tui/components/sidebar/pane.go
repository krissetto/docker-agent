package sidebar

import (
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/subagent"
)

func (m *model) hasTreeContent() bool {
	return len(m.subagentNodes) > 0 || len(m.participantNames()) > 0
}

func (m *model) updateRegionHover(x, y int) tea.Cmd {
	if m.placement != nil && m.mode == ModeVertical {
		row, ok := m.placementRowAt(x, y)
		if ok && row.action == ClickSubagent {
			m.hoveredSubagent = subagent.NodeID(row.payload)
		}
	}
	region, payload := m.HandleClickType(x, y)
	key := ""
	if row, ok := m.placementRowAt(x, y); ok && row.action == ClickWorkingDir {
		key = "directory"
	}
	if control, ok := m.backgroundControlAt(x, y); ok && control == "toggle" {
		key = "background:header"
	}
	if m.mode == ModeVertical && m.backgroundStart >= 0 {
		if m.placement != nil {
			if row, ok := m.placementRowAt(x, y); ok && strings.HasPrefix(row.id, "background:process:") {
				key = "background:" + strings.TrimPrefix(row.id, "background:process:")
			}
		} else {
			contentY := y + m.scrollview.ScrollOffset()
			index := contentY - m.backgroundStart - 1
			if index >= 0 && index < len(m.backgroundRowIDs) {
				key = "background:" + m.backgroundRowIDs[index]
			}
		}
	}
	if control, ok := m.treeControlAt(x, y); ok {
		key = "tree-summary"
		switch {
		case control.team:
			key = "team-summary"
		case control.plans:
			key = "plan-summary"
		case control.todos:
			key = "todo-summary"
		case !control.whole:
			key = "node:" + string(control.id)
		}
	}
	switch region {
	case ClickWorkingDir:
		key = "directory"
	case ClickOpenWorkingDir:
		key = "directory-open"
	case ClickUsageContext:
		key = "context"
	case ClickUsage:
		key = "cost"
	case ClickModel:
		key = "model"
	case ClickThinkingLevel:
		key = "thinking-level"
	case ClickQueuedMessage:
		key = "queue:" + payload + ":text"
	case ClickEditQueuedMessage:
		key = "queue:" + payload + ":edit"
	case ClickRemoveQueuedMessage:
		key = "queue:" + payload + ":remove"
	case ClickSaveTeam:
		key = "team-save"
	case ClickTeamMember:
		key = "teammate:" + payload
	case ClickAgent:
		key = "agent:" + payload
		if m.delegationRoot != nil && payload == m.delegationRoot.Agent {
			key = "node:" + string(m.delegationRoot.ID)
		}
	case ClickSubagent:
		key = "node:" + payload
	case ClickSubagentParent:
		key = "parent:" + payload
	case ClickBackgroundProcess:
		if row, ok := m.placementRowAt(x, y); ok && strings.HasPrefix(row.id, "background:process:") {
			key = strings.TrimPrefix(row.id, "background:process:")
		} else if m.backgroundStart >= 0 {
			index := y + m.scrollview.ScrollOffset() - m.backgroundStart - 1
			if index >= 0 && index < len(m.backgroundRowIDs) {
				key = m.backgroundRowIDs[index]
			}
		}
		if key != "" {
			key = "background:" + key
		}
	case ClickPlanBrowser:
		if row, ok := m.placementRowAt(x, y); ok && row.id == "plan-summary" {
			key = "plan-summary"
		}
	case ClickGit:
		key = ""
	default:
		region = ClickNone
	}
	if row, ok := m.placementRowAt(x, y); ok && strings.HasPrefix(row.id, "todo:") && row.payload != "" {
		key = m.todoHoverKey(row, x-m.layoutCfg.PaddingLeft)
	}
	m.hoveredRegion = region
	gitLine := -1
	if row, ok := m.placementRowAt(x, y); ok && row.action == ClickGit {
		gitLine, _ = strconv.Atoi(row.payload)
	} else if region == ClickGit {
		gitLine, _ = strconv.Atoi(payload)
	}
	if gitLine >= 0 {
		key = "git:" + m.git.rowID(gitLine)
	}
	if m.git.setHovered(gitLine) {
		if previous := m.git.previousHovered; previous >= 0 {
			m.gitHoverLines = append(m.gitHoverLines, previous)
		}
		if gitLine >= 0 {
			m.gitHoverLines = append(m.gitHoverLines, gitLine)
		}
		m.invalidateHover()
	}
	nameKey := ""
	// A disclosure control takes precedence over the name, as in HandleClickType; a
	// narrow hovered row can move the control into the resting name span.
	if _, onControl := m.treeControlAt(x, y); !onControl {
		if identity, ok := m.subagentIdentityColumnsAt(x, y); ok {
			col := x - m.layoutCfg.PaddingLeft
			if col >= identity.nameStart && col < identity.nameEnd && strings.HasPrefix(key, "node:") {
				nameKey = "node-name:" + strings.TrimPrefix(key, "node:")
			}
		}
	}
	return m.setHoverTargets(key, nameKey)
}

func (m *model) decoratePane(lines []string, width int) {
	if m.workingDirRow >= 0 && m.workingDirRow < len(lines) {
		lines[m.workingDirRow] = m.directoryRow(width)
	}
	for row := m.modelStart; row < m.modelEnd; row++ {
		lines[row] = m.modelRowView(width, row-m.modelStart)
	}
	if m.usageReadingLine >= 0 && m.usageReadingLine < len(lines) {
		row := m.usageReadingLine
		cut := min(m.usageContextSegWidth, width)
		left, right := ansi.Cut(lines[row], 0, cut), ansi.Cut(lines[row], cut, width)
		lines[row] = m.hoverText(left, "context") + m.hoverText(right, "cost")
		for row++; row < m.usageSectionEnd; row++ {
			lines[row] = m.hoverText(lines[row], "cost")
		}
	}
}

// Keep semantic blocks spaced; the viewport scrolls rather than squeezing them.
func (m *model) addBreathingRows(lines []string, boundaries []int) []string {
	offsets := make(map[int]int, len(boundaries))
	for _, row := range boundaries {
		offsets[row] = 1
	}
	shifted := make(map[int]int, len(lines)+1)
	result := make([]string, 0, len(lines)+len(boundaries))
	for i, line := range lines {
		if offsets[i] != 0 {
			result = append(result, "")
		}
		shifted[i] = len(result)
		result = append(result, line)
	}
	shifted[len(lines)] = len(result)
	shiftEnd := func(end int) int {
		if end <= 0 {
			return end
		}
		return shifted[end-1] + 1
	}
	if m.backgroundStart >= 0 {
		m.backgroundStart = shifted[m.backgroundStart]
		m.backgroundEnd = shiftEnd(m.backgroundEnd)
		m.backgroundHeader = shifted[m.backgroundHeader]
		if m.backgroundMoreLine >= 0 {
			m.backgroundMoreLine = shifted[m.backgroundMoreLine]
		}
	}
	m.usageSectionEnd = shiftEnd(m.usageSectionEnd)
	if m.usageReadingLine >= 0 {
		m.usageReadingLine = shifted[m.usageReadingLine]
	}
	m.queueEnd = shiftEnd(m.queueEnd)
	m.queueStart = shifted[m.queueStart]
	if m.teamSaveRow >= 0 {
		m.teamSaveRow = shifted[m.teamSaveRow]
	}
	if m.teamHeader >= 0 {
		m.teamHeader = shifted[m.teamHeader]
		if len(m.teamRows) != 0 {
			rows := make(map[int]teamRosterRow, len(m.teamRows))
			for y, row := range m.teamRows {
				rows[shifted[y]] = row
			}
			m.teamRows = rows
		}
	}
	if m.agentIdentityRow >= 0 {
		m.agentIdentityRow = shifted[m.agentIdentityRow]
	}
	m.modelEnd = shiftEnd(m.modelEnd)
	m.modelStart = shifted[m.modelStart]
	if m.todoSummaryLine >= 0 {
		m.todoSummaryLine = shifted[m.todoSummaryLine]
		m.todoEnd = shiftEnd(m.todoEnd)
	}
	if m.planEnd > m.planStart {
		m.planStart = shifted[m.planStart]
		m.planEnd = shiftEnd(m.planEnd)
	}
	if m.gitStart >= 0 {
		m.gitStart = shifted[m.gitStart]
		m.gitEnd = shiftEnd(m.gitEnd)
	}
	m.treeSectionStart = shifted[m.treeSectionStart]
	m.summaryLine = shifted[m.summaryLine]
	if m.workingDirRow >= 0 {
		m.workingDirRow = shifted[m.workingDirRow]
	}
	agents := make(map[int]string, len(m.agentClickZones))
	for row, name := range m.agentClickZones {
		agents[shifted[row]] = name
	}
	m.agentClickZones = agents
	nodes := make(map[int]subagent.NodeID, len(m.subagentHoverZone))
	for row, id := range m.subagentHoverZone {
		nodes[shifted[row]] = id
	}
	m.subagentHoverZone = nodes
	if m.parentLineZone >= 0 {
		m.parentLineZone = shifted[m.parentLineZone]
	}
	return result
}
