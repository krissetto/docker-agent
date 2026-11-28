package commands

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/subagent"
	"github.com/docker/docker-agent/pkg/tui/service"
)

func TestHarnessCandidatesCompleteVerbsThenRosterNames(t *testing.T) {
	options := service.HarnessOptions([]runtime.AgentDetails{
		{Name: "lead", SubagentTargets: []subagent.AllowedSubagent{{Agent: "codex"}}},
		{Name: "codex", Harness: "acp/codex"},
		{Name: "claude", Harness: "claude-code"},
	}, "lead")
	labels := func(c []ArgumentCandidate) []string {
		var out []string
		for _, x := range c {
			out = append(out, x.Label)
		}
		return out
	}
	assert.Equal(t, []string{"new", "switch", "spawn", "codex", "claude"}, labels(HarnessCandidates(options, "")))
	assert.Equal(t, []string{"switch", "spawn"}, labels(HarnessCandidates(options, "s")))
	assert.Equal(t, []string{"codex", "claude"}, labels(HarnessCandidates(options, "new ")))
	assert.Equal(t, "new claude ", HarnessCandidates(options, "new cl")[0].Value)
	spawn := HarnessCandidates(options, "spawn ")
	assert.False(t, spawn[0].Disabled)
	assert.True(t, spawn[1].Disabled, "only the current agent's subagents can be spawned")
	assert.Empty(t, HarnessCandidates(options, "codex "))
}

func TestHarnessCommandIsRegistered(t *testing.T) {
	var found bool
	for _, item := range builtInSessionCommands() {
		found = found || (item.SlashCommand == "/harness" && item.Immediate)
	}
	assert.True(t, found)
}
