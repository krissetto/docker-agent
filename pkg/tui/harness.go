package tui

import (
	"context"
	"fmt"
	"slices"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/service/supervisor"
)

type harnessChildCreatedMsg struct {
	origin    *app.App
	sessionID string
	agent     string
	err       error
	submitErr error
}

// remoteSource reports whether the active view's workspace paths are opaque
// server paths that cannot be browsed locally.
func (m *appModel) remoteSource() bool {
	_, remote := m.application.SessionRuntime().(*runtime.SessionTransport)
	return m.remoteWorkspace || remote
}

func (m *appModel) handleHarnessCommand(msg messages.HarnessCommandMsg) (tea.Model, tea.Cmd) {
	req, err := service.ParseHarnessArgs(msg.Argument)
	if err != nil {
		return m, notification.ErrorCmd(err.Error())
	}
	if req.Action == service.HarnessPick {
		return m.handleOpenHarnessPicker(req.Name)
	}
	option, ok := service.FindHarness(m.sessionState.HarnessOptions(), req.Name)
	if !ok {
		return m, notification.ErrorCmd("No harness named " + req.Name + " in this session's team. Run /harness to browse.")
	}
	switch req.Action {
	case service.HarnessNew:
		return m.handleNewHarnessTab(option.Agent.Name, req.Arg)
	case service.HarnessSwitch:
		if m.application.IsReadOnly() {
			return m, notification.InfoCmd("Read-only view: cannot switch agents")
		}
		return m.handleSwitchAgent(option.Agent.Name)
	default:
		return m.handleSpawnHarnessChild(messages.SpawnHarnessChildMsg{AgentName: option.Agent.Name, ChildName: option.ChildName, Task: req.Arg})
	}
}

func (m *appModel) handleOpenHarnessPicker(selected string) (tea.Model, tea.Cmd) {
	sess := m.application.Session()
	if sess == nil {
		return m, notification.ErrorCmd("No active session")
	}
	_, switcher := m.application.SessionRuntime().(runtime.AgentSwitcher)
	return m, core.CmdHandler(dialog.OpenDialogMsg{Model: dialog.NewHarnessPickerDialog(dialog.HarnessPickerConfig{
		Options:       m.sessionState.HarnessOptions(),
		Selected:      selected,
		CurrentAgent:  m.sessionState.CurrentAgentName(),
		WorkingDir:    sess.WorkingDir,
		PickDirectory: !m.remoteSource(),
		CanSwitch:     switcher && m.application.AttachedSubagent() == nil,
		ReadOnly:      m.application.IsReadOnly(),
	})})
}

func (m *appModel) handleNewHarnessTab(agentName, requested string) (tea.Model, tea.Cmd) {
	sess := m.application.Session()
	if sess == nil {
		return m, notification.ErrorCmd("No active session")
	}
	if requested == "" {
		return m.handleNewAgentSession(messages.NewAgentSessionMsg{AgentName: agentName, WorkingDir: sess.WorkingDir})
	}
	// Remote workspaces are opaque server paths: never stat or rebase them locally.
	dir := requested
	if !m.remoteSource() {
		var err error
		if dir, err = m.resolveNewSessionDir(requested); err != nil {
			return m, notification.ErrorCmd("Cannot open harness: " + err.Error())
		}
	}
	if dir == sess.WorkingDir {
		return m.handleNewAgentSession(messages.NewAgentSessionMsg{AgentName: agentName, WorkingDir: dir})
	}
	// Another workspace needs the host spawner's workspace-bound runtime, not
	// the current view's owner.
	return m.spawnAgentSession(dir, agentName)
}

func (m *appModel) handlePickHarnessWorkingDir(msg messages.PickHarnessWorkingDirMsg) (tea.Model, tea.Cmd) {
	if m.remoteSource() {
		return m, notification.InfoCmd("Remote workspaces cannot be browsed here; use /harness new " + msg.AgentName + " <dir>")
	}
	var recentDirs, favoriteDirs []string
	if m.tuiStore != nil {
		recentDirs, _ = m.tuiStore.GetRecentDirs(m.ctx(), 10)
		favoriteDirs, _ = m.tuiStore.GetFavoriteDirs(m.ctx())
	}
	var workingDir string
	if sess := m.application.Session(); sess != nil {
		workingDir = sess.WorkingDir
	}
	return m, core.CmdHandler(dialog.OpenDialogMsg{Model: dialog.NewAgentWorkingDirPickerDialog(m.ctx(), recentDirs, favoriteDirs, m.tuiStore, workingDir, msg.AgentName)})
}

// handleSpawnHarnessChild creates the child through the parent's own owner so
// the binding stays within the parent's source, submits the optional task,
// then opens the child's canonical view.
func (m *appModel) handleSpawnHarnessChild(msg messages.SpawnHarnessChildMsg) (tea.Model, tea.Cmd) {
	option, ok := service.FindHarness(m.sessionState.HarnessOptions(), msg.AgentName)
	if !ok || option.Agent.Name != msg.AgentName {
		return m, notification.ErrorCmd("Harness is no longer available: " + msg.AgentName)
	}
	if msg.ChildName != "" && msg.ChildName != option.ChildName {
		if !slices.Contains(option.ChildNames, msg.ChildName) {
			return m, notification.ErrorCmd(fmt.Sprintf("%s is no longer a subagent name for %s", msg.ChildName, msg.AgentName))
		}
		option.ChildName = msg.ChildName
	}
	if option.ChildConflict {
		return m, notification.ErrorCmd(fmt.Sprintf("%s cannot spawn %s: its subagent name is ambiguous", m.sessionState.CurrentAgentName(), msg.AgentName))
	}
	if !option.Child {
		return m, notification.ErrorCmd(fmt.Sprintf("%s cannot spawn %s: it is not one of its subagents", m.sessionState.CurrentAgentName(), msg.AgentName))
	}
	current := m.application.Session()
	if current == nil {
		return m, notification.ErrorCmd("No active session")
	}
	if m.application.IsReadOnly() {
		return m, notification.InfoCmd("Read-only view: cannot spawn children")
	}
	if m.application.SessionRuntime() == nil {
		return m, notification.InfoCmd("Spawning harness children is not supported for this session")
	}
	child := session.New(session.WithAgentName(msg.AgentName), session.WithWorkingDir(current.WorkingDir), session.WithToolsApproved(current.ToolsApproved), session.WithSafetyPolicy(current.GetSafetyPolicy()), session.WithHideToolResults(current.HideToolResults))
	// The runtime admits children by the parent's configured display name.
	binding := runtime.SessionBinding{AgentName: option.ChildName, ParentSessionID: current.ID}
	owner, origin, ctx, task := m.supervisor, m.application, m.ctx(), msg.Task
	return m, tea.Batch(notification.InfoCmd("Spawning "+msg.AgentName+"…"), func() tea.Msg {
		result := harnessChildCreatedMsg{origin: origin, agent: msg.AgentName}
		result.err = owner.WithSessionOwner(ctx, current.ID, func(ctx context.Context, resources supervisor.ViewOwnerResources) error {
			handle, err := resources.Sessions.CreateSession(ctx, child, binding)
			if err != nil {
				return err
			}
			result.sessionID = handle.ID()
			if task != "" {
				_, result.submitErr = handle.Submit(ctx, runtime.TurnInput{Content: task})
			}
			return nil
		})
		return result
	})
}

func (m *appModel) finishHarnessChild(msg harnessChildCreatedMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		return m, notification.ErrorCmd(fmt.Sprintf("Cannot spawn %s: %v", msg.agent, msg.err))
	}
	var cmds []tea.Cmd
	if msg.submitErr != nil {
		cmds = append(cmds, notification.WarningCmd(fmt.Sprintf("%s started idle: task not submitted: %v", msg.agent, msg.submitErr)))
	}
	if m.application != msg.origin || m.contextClosed {
		return m, tea.Batch(append(cmds, notification.SuccessCmd(msg.agent+" spawned; open it from /subagents"))...)
	}
	return m, tea.Batch(append(cmds, m.beginSubagentOpening("", msg.sessionID, msg.agent, msg.agent))...)
}
