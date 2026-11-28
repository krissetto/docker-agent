package leantui

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/docker/docker-agent/pkg/leantui/ui"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/service/supervisor"
)

func (m *model) handleHarnessCommand(ctx context.Context, arg string) {
	req, err := service.ParseHarnessArgs(arg)
	if err != nil {
		m.reportCapability(err.Error(), nil)
		return
	}
	options := m.sessionState.HarnessOptions()
	if req.Action == service.HarnessPick {
		m.offerHarnesses(options, req.Name)
		return
	}
	option, ok := service.FindHarness(options, req.Name)
	if !ok {
		m.reportCapability("No harness named "+req.Name+" in this session's team. Run /harness to browse.", nil)
		return
	}
	switch req.Action {
	case service.HarnessNew:
		m.openHarnessViewer(ctx, option, req.Arg)
	case service.HarnessSwitch:
		m.switchHarness(ctx, option)
	default:
		m.spawnHarnessChild(ctx, option, req.Arg)
	}
}

// harnessUnavailable explains why an action cannot run here; empty means it can.
func (m *model) harnessUnavailable(action service.HarnessAction, option service.HarnessOption) string {
	switch action {
	case service.HarnessSwitch:
		switch {
		case m.app.IsReadOnly():
			return "read-only view"
		case option.Current:
			return "already current"
		case m.app.AttachedSubagent() != nil:
			return "attached views cannot switch agents"
		}
	case service.HarnessSpawn:
		switch {
		case m.app.IsReadOnly():
			return "read-only view"
		case option.ChildConflict:
			return "its subagent name is ambiguous for " + m.sessionState.CurrentAgentName()
		case !option.Child:
			return "not a subagent of " + m.sessionState.CurrentAgentName()
		}
	}
	return ""
}

// offerHarnesses lists the roster's harnesses and scopes completion to the
// actions available in this view, so the editor doubles as the picker.
func (m *model) offerHarnesses(options []service.HarnessOption, only string) {
	if len(options) == 0 {
		m.reportCapability("No harnesses in this session's team. Add an agent with a harness: block to its config.", nil)
		return
	}
	var lines []string
	var choices []ui.Command
	add := func(value, desc string) {
		choices = append(choices, ui.Command{Name: value, Desc: desc, Value: value, MatchScore: harnessMatch(value)})
	}
	for _, o := range options {
		if only != "" && o.Agent.Name != only && !slices.Contains(o.Aliases(), only) {
			continue
		}
		meta := []string{o.Agent.Harness}
		if aliases := o.Aliases(); len(aliases) > 0 {
			meta = append(meta, "as "+strings.Join(aliases, ", "))
		}
		if o.Current {
			meta = append(meta, "current")
		}
		line := o.Agent.Name + " (" + strings.Join(meta, " · ") + ")"
		if desc := strings.Join(strings.Fields(o.Agent.Description), " "); desc != "" {
			line += ": " + desc
		}
		lines = append(lines, line)
		add("new "+o.Agent.Name, "New viewer in "+m.app.Session().WorkingDir)
		if reason := m.harnessUnavailable(service.HarnessSwitch, o); reason == "" {
			add("switch "+o.Agent.Name, "Continue this conversation with "+o.Agent.Name)
		}
		if reason := m.harnessUnavailable(service.HarnessSpawn, o); reason == "" {
			add("spawn "+o.Agent.Name+" ", "Child of this session; type its task")
		} else {
			lines = append(lines, "  spawn unavailable: "+reason)
		}
	}
	if len(lines) == 0 {
		m.reportCapability("No harness named "+only+" in this session's team.", nil)
		return
	}
	m.reportCapability("Harnesses:\n"+strings.Join(lines, "\n")+"\n"+service.HarnessUsage, nil)
	m.completeArgument("harness", choices)
}

func harnessMatch(value string) func(string) (int, bool) {
	return func(query string) (int, bool) {
		switch {
		case strings.HasPrefix(value, query):
			return 2, true
		case strings.Contains(value, query):
			return 1, true
		}
		return 0, false
	}
}

// openHarnessViewer opens a new session through the host spawner, which owns
// the runtime for the requested workspace.
func (m *model) openHarnessViewer(ctx context.Context, option service.HarnessOption, directory string) {
	if m.spawnSession == nil || m.viewers == nil {
		m.reportCapability("Session spawning is not configured by this host.", nil)
		return
	}
	// The host spawner loads its own source; only a view confirmed under that
	// source may name the agent, since another source may reuse the name.
	provenance, ok := m.sessionViews.(interface {
		RuntimeProvenance(runtime.SessionRuntime) (supervisor.ViewOwnerIdentity, bool)
	})
	var origin supervisor.ViewOwnerIdentity
	if ok {
		origin, ok = provenance.RuntimeProvenance(m.app.SessionRuntime())
	}
	if !ok {
		m.reportCapability("Cannot open "+option.Agent.Name+": this view's source is unconfirmed. Open it from a session of the startup source.", nil)
		return
	}
	if directory == "" {
		directory = m.app.Session().WorkingDir
	}
	request := supervisor.SpawnRequest{Agent: option.Agent.Name, Origin: origin}
	application, cleanup, err := m.spawnSession(supervisor.WithSpawnRequest(ctx, request), directory, nil)
	if err != nil {
		m.reportCapability(nil, fmt.Errorf("cannot open %s: %w", option.Agent.Name, err))
		return
	}
	if application == nil || application.Session() == nil || application.SessionHandle() == nil {
		if cleanup != nil {
			cleanup()
		}
		m.reportCapability("Host returned no usable session.", nil)
		return
	}
	m.admitViewer(ctx, application, cleanup)
}

func (m *model) switchHarness(ctx context.Context, option service.HarnessOption) {
	if reason := m.harnessUnavailable(service.HarnessSwitch, option); reason != "" {
		m.reportCapability("Cannot switch to "+option.Agent.Name+": "+reason+".", nil)
		return
	}
	oldID := m.app.Session().ID
	commit, rollback, err := m.app.SwitchAgentTransactional(ctx, option.Agent.Name)
	if err != nil {
		m.reportCapability(nil, fmt.Errorf("cannot switch to %s: %w", option.Agent.Name, err))
		return
	}
	sess := m.app.Session()
	if m.viewers != nil && m.viewers.store != nil {
		if err := m.viewers.store.ReplaceTab(ctx, oldID, sess.ID, sess.WorkingDir); err != nil {
			if rollbackErr := rollback(); rollbackErr != nil {
				err = fmt.Errorf("%w; rollback: %w", err, rollbackErr)
			}
			m.reportCapability(nil, fmt.Errorf("cannot switch to %s: %w", option.Agent.Name, err))
			return
		}
	}
	m.resetConversation()
	commit()
	m.status.Agent = option.Agent.Name
	m.refreshCommands(ctx)
	m.reportCapability("Switched to "+option.Agent.Name+"; the conversation continues with it.", nil)
}

// spawnHarnessChild binds the child to this view's session within its own
// source, submits the optional task and attaches the child's canonical view.
func (m *model) spawnHarnessChild(ctx context.Context, option service.HarnessOption, task string) {
	if reason := m.harnessUnavailable(service.HarnessSpawn, option); reason != "" {
		m.reportCapability("Cannot spawn "+option.Agent.Name+": "+reason+".", nil)
		return
	}
	if m.viewers == nil {
		m.reportCapability("Live viewer navigation requires the running lean event loop.", nil)
		return
	}
	sessions := m.app.SessionRuntime()
	if sessions == nil {
		m.reportCapability("Spawning harness children is not supported for this session.", nil)
		return
	}
	parent := m.app.Session()
	child := session.New(session.WithAgentName(option.Agent.Name), session.WithWorkingDir(parent.WorkingDir))
	handle, err := sessions.CreateSession(ctx, child, runtime.SessionBinding{AgentName: option.ChildName, ParentSessionID: parent.ID})
	if err != nil {
		m.reportCapability(nil, fmt.Errorf("cannot spawn %s: %w", option.Agent.Name, err))
		return
	}
	if task = strings.TrimSpace(task); task != "" {
		if _, err := handle.Submit(ctx, runtime.TurnInput{Content: task}); err != nil {
			m.reportCapability(nil, fmt.Errorf("%s started idle: task not submitted: %w", option.Agent.Name, err))
		}
	}
	m.openCanonicalViewer(ctx, handle.ID(), option.Agent.Name)
}

// applyHarnessPlan prints the read-only harness plan compactly: the full list
// when its steps change, otherwise one progress line. Replays only record it.
func (m *model) applyHarnessPlan(entries []runtime.HarnessPlanEntry, replay bool) {
	previous := m.harnessPlan
	m.harnessPlan = slices.Clone(entries)
	if replay || len(entries) == 0 {
		return
	}
	done, total := service.HarnessPlanProgress(entries)
	header := fmt.Sprintf("Plan %d/%d (read-only)", done, total)
	if !samePlanSteps(previous, entries) {
		m.addNotice("", header+"\n"+strings.Join(service.HarnessPlanLines(entries), "\n"), ui.StMuted())
		return
	}
	changed := false
	for i, e := range entries {
		if e.Status != previous[i].Status {
			changed = true
			if e.Status != "pending" {
				header += " · " + service.HarnessPlanLines(entries[i : i+1])[0]
			}
		}
	}
	if changed {
		m.addNotice("", header, ui.StMuted())
	}
}

func samePlanSteps(a, b []runtime.HarnessPlanEntry) bool {
	return slices.EqualFunc(a, b, func(x, y runtime.HarnessPlanEntry) bool { return x.Content == y.Content })
}
