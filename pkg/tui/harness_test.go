package tui

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/subagent"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/service/supervisor"
)

func harnessFixtureRoster(root *appModel, targets ...subagent.AllowedSubagent) {
	root.sessionState.SetAvailableAgents([]runtime.AgentDetails{
		{Name: "director"},
		{Name: "worker", Harness: "acp/codex", SubagentTargets: targets},
	})
	root.sessionState.SetCurrentAgentName("worker")
}

func TestHarnessSpawnBindsChildToParentAndOpensCanonicalView(t *testing.T) {
	for _, remote := range []bool{false, true} {
		t.Run(map[bool]string{false: "local", true: "remote"}[remote], func(t *testing.T) {
			f := newAgentPickerFixture(t, remote)
			root := f.root
			harnessFixtureRoster(root, subagent.AllowedSubagent{Agent: "worker"})
			parent := root.application.Session()
			_, cmd := root.handleHarnessCommand(messages.HarnessCommandMsg{Argument: "spawn worker"})
			created, ok := firstOfType[harnessChildCreatedMsg](collectMsgs(cmd))
			require.True(t, ok)
			require.NoError(t, created.err)
			require.NoError(t, created.submitErr)
			require.NotEmpty(t, created.sessionID)
			require.Equal(t, parent.ID, root.application.Session().ID, "spawning never retargets the parent view")

			_, open := root.finishHarnessChild(created)
			opened, ok := firstOfType[subagentOpenedMsg](collectMsgs(open))
			require.True(t, ok)
			require.NoError(t, opened.err)
			child := opened.application.Session()
			require.Equal(t, created.sessionID, child.ID)
			require.Equal(t, parent.ID, child.ParentID)
			require.Equal(t, "worker", child.AgentName)
			root.finishSubagentOpening(opened)
			require.Equal(t, created.sessionID, root.application.Session().ID)
		})
	}
}

func TestHarnessSpawnRequiresAllowedTargetAndWritableView(t *testing.T) {
	f := newAgentPickerFixture(t, false)
	root := f.root
	harnessFixtureRoster(root)
	_, cmd := root.handleHarnessCommand(messages.HarnessCommandMsg{Argument: "spawn worker do it"})
	_, ok := firstOfType[harnessChildCreatedMsg](collectMsgs(cmd))
	require.False(t, ok, "a harness outside the current agent's subagents is never created")

	_, cmd = root.handleHarnessCommand(messages.HarnessCommandMsg{Argument: "spawn director"})
	_, ok = firstOfType[harnessChildCreatedMsg](collectMsgs(cmd))
	require.False(t, ok, "non-harness agents are not part of the harness catalog")
}

func TestHarnessNewOpensTabInSameWorkspaceThroughCurrentOwner(t *testing.T) {
	f := newAgentPickerFixture(t, false)
	root := f.root
	harnessFixtureRoster(root)
	source := root.application.Session()
	_, cmd := root.handleHarnessCommand(messages.HarnessCommandMsg{Argument: "new worker " + source.WorkingDir})
	result, ok := firstOfType[hostedLoadResult](collectMsgs(cmd))
	require.True(t, ok)
	require.NoError(t, result.err)
	next := result.data.application.Session()
	require.Equal(t, "worker", next.AgentName)
	require.Equal(t, source.WorkingDir, next.WorkingDir)
	require.Empty(t, next.ParentID)
}

func TestHarnessNewInOtherWorkspaceSendsConfirmedOriginToHostSpawner(t *testing.T) {
	for _, remote := range []bool{false, true} {
		t.Run(map[bool]string{false: "local", true: "remote"}[remote], func(t *testing.T) {
			requests := make(chan supervisor.SpawnRequest, 1)
			f := newAgentPickerFixture(t, remote, func(ctx context.Context, _ string) (supervisor.SpawnedSession, error) {
				request, _ := supervisor.SpawnRequestFrom(ctx)
				requests <- request
				return supervisor.SpawnedSession{}, errors.New("captured")
			})
			root := f.root
			harnessFixtureRoster(root)
			other := t.TempDir()
			if remote {
				other = "/server/other"
			}
			_, cmd := root.handleHarnessCommand(messages.HarnessCommandMsg{Argument: "new worker " + other})
			collectMsgs(cmd)
			request := <-requests
			require.Equal(t, "worker", request.Agent)
			require.Equal(t, "parent-navigation-team", request.Origin.Source)
			require.NotNil(t, request.Origin.Scope)

			_, cmd = root.Update(messages.SpawnSessionMsg{WorkingDir: other})
			collectMsgs(cmd)
			select {
			case plain := <-requests:
				require.Empty(t, plain.Agent, "generic /new carries no agent request")
			default:
			}
		})
	}
}

func TestHarnessPickerReflectsViewCapabilities(t *testing.T) {
	for _, remote := range []bool{false, true} {
		t.Run(map[bool]string{false: "local", true: "remote"}[remote], func(t *testing.T) {
			f := newAgentPickerFixture(t, remote)
			root := f.root
			harnessFixtureRoster(root, subagent.AllowedSubagent{Agent: "worker"})
			_, cmd := root.handleHarnessCommand(messages.HarnessCommandMsg{})
			opened, ok := cmd().(dialog.OpenDialogMsg)
			require.True(t, ok)
			opened.Model.SetSize(120, 40)
			view := opened.Model.View()
			require.Contains(t, view, "Harnesses (1)")
			require.Contains(t, view, "acp/codex")
			require.Equal(t, remote, root.remoteSource(), "remote workspaces are never browsed locally")
		})
	}
}

func TestHarnessPlanShowsInTodosPanelReadOnly(t *testing.T) {
	f := newAgentPickerFixture(t, false)
	root := f.root
	owner := root.paneFocus()
	root.ingestPanelEvent(owner, &runtime.HarnessPlanEvent{SessionID: root.application.Session().ID, Entries: []runtime.HarnessPlanEntry{{Content: "read", Status: "completed"}, {Content: "edit", Status: "in_progress"}}})
	var label string
	for _, element := range root.panelElements() {
		if element.ID == messages.PanelTodos {
			label = element.Label
		}
	}
	require.Equal(t, "1/2 plan", label)
	require.Equal(t, []string{"✓ read", "▸ edit"}, service.HarnessPlanLines(root.panelData[owner].harnessPlan))
}
