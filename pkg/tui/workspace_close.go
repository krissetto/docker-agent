package tui

import (
	"slices"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/dialog"
)

type workspaceCloseRoute struct {
	id         string
	generation uint64
}

type workspaceCloseRequest struct {
	owner    *paneWorkspace
	group    *paneGroup
	routes   []workspaceCloseRoute
	consumed bool
}

type workspaceCloseConfirmedMsg struct{ request *workspaceCloseRequest }

func (m *appModel) handleCloseWorkspace(sessionID string) (tea.Model, tea.Cmd) {
	if cmd, ok := m.prepareReviewInputTransition(); !ok {
		return m, cmd
	}
	if m.dialogMgr.Open() || m.dialogMgr.Closing() {
		return m, nil
	}
	owner := m.paneWorkspaces.byRoute[sessionID]
	if owner == nil {
		return m, nil
	}
	owner.ensureGroups()
	group := owner.groupByRoute[sessionID]
	if group == nil {
		group = owner.focusedGroup()
	}
	if group == nil {
		return m, nil
	}
	ids := slices.Clone(group.tabs)
	if len(ids) <= 1 {
		return m.handleCloseTab(sessionID)
	}
	request := &workspaceCloseRequest{owner: owner, group: group}
	for _, id := range ids {
		generation, ok := m.supervisor.RouteGeneration(id)
		if !ok {
			return m, nil
		}
		request.routes = append(request.routes, workspaceCloseRoute{id: id, generation: generation})
	}
	return m.forwardDialog(dialog.OpenDialogMsg{Model: dialog.NewCloseWorkspaceDialog(len(ids), core.CmdHandler(workspaceCloseConfirmedMsg{request: request}))})
}

func (m *appModel) confirmCloseWorkspace(request *workspaceCloseRequest) (tea.Model, tea.Cmd) {
	if cmd, ok := m.prepareReviewInputTransition(); !ok {
		return m, cmd
	}
	if request == nil || request.consumed || m.contextClosed {
		return m, nil
	}
	request.consumed = true
	if request.owner == nil || request.group == nil || !slices.Contains(request.owner.groups, request.group) {
		return m, notification.InfoCmd("The workspace changed; no panes were closed.")
	}
	ids := slices.Clone(request.group.tabs)
	valid := len(ids) == len(request.routes)
	for _, route := range request.routes {
		generation, ok := m.supervisor.RouteGeneration(route.id)
		valid = valid && ok && generation == route.generation && m.paneWorkspaces.byRoute[route.id] == request.owner && request.owner.groupByRoute[route.id] == request.group && slices.Contains(ids, route.id)
	}
	if !valid {
		return m, notification.InfoCmd("The workspace changed; no panes were closed.")
	}
	m.cancelSessionOpening()
	// Never partially detach the last workspace or bypass the global exit guard.
	if len(ids) == m.supervisor.Count() {
		return m.forwardDialog(dialog.OpenDialogMsg{Model: dialog.NewExitConfirmationDialog()})
	}

	wasActive := slices.Contains(ids, m.supervisor.ActiveID())
	// Retain every runtime owner before detaching any root or descendant view.
	for _, id := range ids {
		m.supervisor.RetainCleanupUntilShutdown(id)
	}
	if index := slices.Index(ids, m.supervisor.ActiveID()); index >= 0 {
		activeID := ids[index]
		ids = append(slices.Delete(ids, index, index+1), activeID)
	}
	var cmds []tea.Cmd
	for _, id := range ids {
		_, cmd := m.closeTabView(id, false)
		cmds = append(cmds, cmd)
	}
	tabs, active := m.supervisor.GetTabs()
	cmds = append(cmds, m.setTabs(tabs, active))
	if wasActive {
		nextFocus := ""
		if m.paneWorkspaces.active != nil {
			nextFocus = m.paneWorkspaces.active.focus
		}
		if nextFocus == "" && len(tabs) > 0 {
			nextFocus = tabs[min(active, len(tabs)-1)].SessionID
		}
		if nextFocus != "" {
			_, cmd := m.handleSwitchTab(nextFocus)
			cmds = append(cmds, cmd)
		}
	} else {
		cmds = append(cmds, m.resizeAll())
	}
	return m, tea.Batch(cmds...)
}
