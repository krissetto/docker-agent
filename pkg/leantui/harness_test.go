package leantui

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/subagent"
	"github.com/docker/docker-agent/pkg/tui/service/supervisor"
)

func leanHarnessRoster(m *model, targets ...subagent.AllowedSubagent) {
	m.sessionState.SetAvailableAgents([]runtime.AgentDetails{
		{Name: "root", SubagentTargets: targets},
		{Name: "worker", Harness: "acp/codex", Description: "Codex over ACP"},
	})
	m.sessionState.SetCurrentAgentName("root")
}

func TestLeanHarnessListsRosterAndScopesCompletion(t *testing.T) {
	f := newViewerLifecycleFixture(t)
	leanHarnessRoster(f.m, subagent.AllowedSubagent{Agent: "worker", Name: "coder"})
	require.True(t, f.m.handleSlash(t.Context(), "/harness", busySubmitSteer))
	text := viewerLifecycleText(f.m)
	assert.Contains(t, text, "worker (acp/codex · as coder): Codex over ACP")
	assert.Contains(t, text, "Usage: /harness [name]")
	assert.Equal(t, "/harness ", f.m.screen.Editor.Text())
	var values []string
	for f.m.screen.Autocomplete.Active {
		current, ok := f.m.screen.Autocomplete.Current()
		require.True(t, ok)
		if len(values) > 0 && values[len(values)-1] == current.Value {
			break
		}
		values = append(values, current.Value)
		f.m.screen.Autocomplete.MoveDown()
	}
	assert.Equal(t, []string{"new worker", "switch worker", "spawn worker "}, values)
}

func TestLeanHarnessSpawnBindsChildAndAttachesItsView(t *testing.T) {
	f := newViewerLifecycleFixture(t)
	// The roster mirrors the runtime's configured targets for root.
	leanHarnessRoster(f.m, subagent.AllowedSubagent{Agent: "worker"})
	parent := f.root.Session()
	require.True(t, f.m.handleSlash(t.Context(), "/harness spawn worker", busySubmitSteer))
	require.NotSame(t, f.root, f.m.app, ansi.Strip(viewerLifecycleText(f.m)))
	child := f.m.app.Session()
	assert.Equal(t, parent.ID, child.ParentID)
	assert.Equal(t, "worker", child.AgentName)
	_, ok := f.local.SubagentNodeForSession(child.ID)
	assert.True(t, ok, "the child joins the parent's tree")
	assert.Empty(t, f.provider.calls, "no task means the child starts idle")
	require.True(t, f.m.handleSlash(t.Context(), "/back", busySubmitSteer))
	assert.Same(t, f.root, f.m.app)
}

func TestLeanHarnessRejectsUnavailableActions(t *testing.T) {
	f := newViewerLifecycleFixture(t)
	leanHarnessRoster(f.m)
	before := f.m.app
	require.True(t, f.m.handleSlash(t.Context(), "/harness spawn worker go", busySubmitSteer))
	assert.Same(t, before, f.m.app)
	assert.Contains(t, viewerLifecycleText(f.m), "Cannot spawn worker: not a subagent of root.")
	require.True(t, f.m.handleSlash(t.Context(), "/harness switch root", busySubmitSteer))
	assert.Contains(t, viewerLifecycleText(f.m), "No harness named root")
	require.True(t, f.m.handleSlash(t.Context(), "/harness new worker", busySubmitSteer))
	assert.Contains(t, viewerLifecycleText(f.m), "Session spawning is not configured by this host.")
}

func TestLeanHarnessPlanPrintsStepsThenProgress(t *testing.T) {
	m := bareModel(40)
	plan := []runtime.HarnessPlanEntry{{Content: "read", Status: "in_progress"}, {Content: "edit", Status: "pending"}}
	m.applyHarnessPlan(plan, true)
	assert.NotContains(t, viewerLifecycleText(m), "Plan", "replays only record the plan")
	m.harnessPlan = nil
	m.applyHarnessPlan(plan, false)
	text := viewerLifecycleText(m)
	assert.Contains(t, text, "Plan 0/2 (read-only)")
	assert.Contains(t, text, "▸ read")
	assert.Contains(t, text, "○ edit")
	m.applyHarnessPlan(plan, false)
	assert.Equal(t, 1, strings.Count(viewerLifecycleText(m), "Plan "), "unchanged plans are not repeated")
	m.applyHarnessPlan([]runtime.HarnessPlanEntry{{Content: "read", Status: "completed"}, {Content: "edit", Status: "in_progress"}}, false)
	assert.Contains(t, viewerLifecycleText(m), "Plan 1/2 (read-only) · ✓ read · ▸ edit")
}

type leanProvenance struct {
	supervisor.SessionViewAcquirer
	origin supervisor.ViewOwnerIdentity
	known  runtime.SessionRuntime
}

func (p leanProvenance) RuntimeProvenance(sessions runtime.SessionRuntime) (supervisor.ViewOwnerIdentity, bool) {
	return p.origin, sessions == p.known
}

func TestLeanHarnessNewRequiresConfirmedSourceAndForwardsIt(t *testing.T) {
	f := newViewerLifecycleFixture(t)
	leanHarnessRoster(f.m)
	var requests []supervisor.SpawnRequest
	f.m.spawnSession = func(ctx context.Context, _ string, _ *session.Session) (*app.App, func(), error) {
		request, _ := supervisor.SpawnRequestFrom(ctx)
		requests = append(requests, request)
		return nil, nil, errors.New("captured")
	}
	require.True(t, f.m.handleSlash(t.Context(), "/harness new worker /elsewhere", busySubmitSteer))
	assert.Empty(t, requests, "an unconfirmed view never reaches the spawner")
	assert.Contains(t, viewerLifecycleText(f.m), "this view's source is unconfirmed")

	origin := supervisor.ViewOwnerIdentity{Scope: supervisor.NewViewOwnerScope(), Source: "startup.yaml"}
	f.m.sessionViews = leanProvenance{origin: origin, known: f.root.SessionRuntime()}
	require.True(t, f.m.handleSlash(t.Context(), "/harness new worker /elsewhere", busySubmitSteer))
	require.Len(t, requests, 1)
	assert.Equal(t, supervisor.SpawnRequest{Agent: "worker", Origin: origin}, requests[0])
}
