package service

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/subagent"
)

func harnessRoster() []runtime.AgentDetails {
	return []runtime.AgentDetails{
		{Name: "lead", SubagentTargets: []subagent.AllowedSubagent{{Agent: "codex", Name: "coder"}, {Agent: "claude"}}},
		{Name: "codex", Harness: "acp/codex"},
		{Name: "helper"},
		{Name: "claude", Harness: "claude-code"},
		{Name: "pi", Harness: "acp/custom"},
	}
}

func TestHarnessOptionsAreTheRosterHarnessesWithChildPolicy(t *testing.T) {
	options := HarnessOptions(harnessRoster(), "lead")
	require.Len(t, options, 3)
	assert.Equal(t, []string{"codex", "claude", "pi"}, []string{options[0].Agent.Name, options[1].Agent.Name, options[2].Agent.Name})
	assert.True(t, options[0].Child)
	assert.Equal(t, "coder", options[0].ChildName)
	assert.Equal(t, "coder", options[0].Alias())
	assert.True(t, options[1].Child)
	assert.Equal(t, "claude", options[1].ChildName)
	assert.Empty(t, options[1].Alias())
	assert.False(t, options[2].Child)

	current := HarnessOptions(harnessRoster(), "codex")
	assert.True(t, current[0].Current)
	assert.False(t, current[0].Child, "only the current agent's targets are spawnable")
	assert.Nil(t, HarnessOptions(nil, "lead"))
}

func TestFindHarnessMatchesExactNamesAndAliasesOnly(t *testing.T) {
	options := HarnessOptions(harnessRoster(), "lead")
	for name, want := range map[string]string{"codex": "codex", "coder": "codex", "claude": "claude"} {
		found, ok := FindHarness(options, name)
		require.True(t, ok, name)
		assert.Equal(t, want, found.Agent.Name)
	}
	for _, name := range []string{"cod", "helper", "lead", ""} {
		_, ok := FindHarness(options, name)
		assert.False(t, ok, name)
	}
}

func TestParseHarnessArgs(t *testing.T) {
	for input, want := range map[string]HarnessRequest{
		"":                          {Action: HarnessPick},
		"  codex ":                  {Action: HarnessPick, Name: "codex"},
		"new codex":                 {Action: HarnessNew, Name: "codex"},
		"new codex /tmp/work tree":  {Action: HarnessNew, Name: "codex", Arg: "/tmp/work tree"},
		"switch codex":              {Action: HarnessSwitch, Name: "codex"},
		"spawn codex":               {Action: HarnessSpawn, Name: "codex"},
		"spawn codex fix the tests": {Action: HarnessSpawn, Name: "codex", Arg: "fix the tests"},
	} {
		got, err := ParseHarnessArgs(input)
		require.NoError(t, err, input)
		assert.Equal(t, want, got, input)
	}
	for _, input := range []string{"new", "spawn", "switch codex extra", "codex extra"} {
		_, err := ParseHarnessArgs(input)
		assert.EqualError(t, err, HarnessUsage, input)
	}
}

func TestHarnessPlanPresentation(t *testing.T) {
	entries := []runtime.HarnessPlanEntry{
		{Content: "read  code", Status: "completed"},
		{Content: "fix bug", Status: "in_progress", Priority: "high"},
		{Content: "run tests", Status: "pending"},
	}
	done, total := HarnessPlanProgress(entries)
	assert.Equal(t, 1, done)
	assert.Equal(t, 3, total)
	assert.Equal(t, []string{"✓ read code", "▸ fix bug (high)", "○ run tests"}, HarnessPlanLines(entries))
}

func TestHarnessOptionsHandleDuplicateAndAmbiguousAliases(t *testing.T) {
	roster := []runtime.AgentDetails{
		{Name: "lead", SubagentTargets: []subagent.AllowedSubagent{
			{Agent: "codex", Name: "coder"},
			{Agent: "codex", Name: "fixer"},
			{Agent: "pi", Name: "claude"},
			{Agent: "claude"},
		}},
		{Name: "codex", Harness: "acp/codex"},
		{Name: "claude", Harness: "claude-code"},
		{Name: "pi", Harness: "acp/custom"},
	}
	options := HarnessOptions(roster, "lead")
	require.Len(t, options, 3)
	codex, claude, pi := options[0], options[1], options[2]
	assert.Equal(t, []string{"coder", "fixer"}, codex.Aliases())
	assert.Equal(t, "coder", codex.ChildName)
	assert.False(t, claude.Child, "claude is both an agent target and pi's alias; the runtime would bind pi")
	assert.True(t, claude.ChildConflict)
	assert.False(t, pi.Child)
	assert.True(t, pi.ChildConflict)

	fixer, ok := FindHarness(options, "fixer")
	require.True(t, ok)
	assert.Equal(t, "codex", fixer.Agent.Name)
	assert.Equal(t, "fixer", fixer.ChildName, "a typed alias is the bound child name")
	byName, ok := FindHarness(options, "claude")
	require.True(t, ok)
	assert.Equal(t, "claude", byName.Agent.Name, "agent names win over another harness's alias")
}
