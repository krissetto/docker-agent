package dialog

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/subagent"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service"
)

func testHarnessPicker(t *testing.T, cfg HarnessPickerConfig) *harnessPickerDialog {
	t.Helper()
	if cfg.Options == nil {
		cfg.Options = service.HarnessOptions([]runtime.AgentDetails{
			{Name: "lead", SubagentTargets: []subagent.AllowedSubagent{{Agent: "codex", Name: "coder"}}},
			{Name: "codex", Harness: "acp/codex", Description: "Codex over ACP"},
			{Name: "claude", Harness: "claude-code", Description: "Claude Code"},
		}, "lead")
	}
	cfg.CurrentAgent = "lead"
	if cfg.WorkingDir == "" {
		cfg.WorkingDir = "/work"
	}
	d := NewHarnessPickerDialog(cfg).(*harnessPickerDialog)
	d.SetSize(100, 30)
	return d
}

func pressHarness(d *harnessPickerDialog, keys ...string) tea.Cmd {
	var cmd tea.Cmd
	for _, k := range keys {
		msg := tea.KeyPressMsg{Code: []rune(k)[0], Text: k}
		switch k {
		case "enter":
			msg = tea.KeyPressMsg{Code: tea.KeyEnter}
		case "esc":
			msg = tea.KeyPressMsg{Code: tea.KeyEscape}
		case "down":
			msg = tea.KeyPressMsg{Code: tea.KeyDown}
		case "tab":
			msg = tea.KeyPressMsg{Code: tea.KeyTab}
		}
		_, cmd = d.Update(msg)
	}
	return cmd
}

func TestHarnessPickerListsSourceHarnessesAndOpensNewTabHere(t *testing.T) {
	d := testHarnessPicker(t, HarnessPickerConfig{PickDirectory: true, CanSwitch: true})
	view := ansi.Strip(d.View())
	for _, want := range []string{"Harnesses (2)", "codex", "acp/codex", "as coder", "child ok", "Codex over ACP", "claude", "Workspace: /work", "New tab", "Spawn child"} {
		assert.Contains(t, view, want)
	}
	assert.NotContains(t, view, "lead  ")
	require.Contains(t, collectMsgs(pressHarness(d, "enter")), tea.Msg(messages.NewAgentSessionMsg{AgentName: "codex", WorkingDir: "/work"}))
	require.Contains(t, collectMsgs(pressHarness(d, "down", "w")), tea.Msg(messages.PickHarnessWorkingDirMsg{AgentName: "claude"}))
	require.Contains(t, collectMsgs(pressHarness(d, "s")), tea.Msg(messages.SwitchAgentMsg{AgentName: "claude"}))
}

func TestHarnessPickerExplainsAndBlocksUnavailableActions(t *testing.T) {
	d := testHarnessPicker(t, HarnessPickerConfig{Selected: "claude"})
	view := ansi.Strip(d.View())
	assert.Contains(t, view, "lead does not list claude as a subagent")
	for _, k := range []string{"c", "s", "w"} {
		assert.Nil(t, pressHarness(d, k), k)
	}
	assert.Nil(t, d.task)

	remote := testHarnessPicker(t, HarnessPickerConfig{Selected: "coder", CanSwitch: true})
	assert.Contains(t, ansi.Strip(remote.View()), "Remote workspaces: use /harness new codex <dir>")

	readOnly := testHarnessPicker(t, HarnessPickerConfig{CanSwitch: true, PickDirectory: true, ReadOnly: true})
	assert.Contains(t, ansi.Strip(readOnly.View()), "Read-only view: cannot spawn children")
	assert.Nil(t, pressHarness(readOnly, "c"))
	assert.Nil(t, pressHarness(readOnly, "s"))
	require.Contains(t, collectMsgs(pressHarness(readOnly, "enter")), tea.Msg(messages.NewAgentSessionMsg{AgentName: "codex", WorkingDir: "/work"}))
}

func TestHarnessPickerSpawnCollectsTaskAndStepsBack(t *testing.T) {
	d := testHarnessPicker(t, HarnessPickerConfig{})
	pressHarness(d, "c")
	require.NotNil(t, d.task)
	assert.Contains(t, ansi.Strip(d.View()), "Spawn codex as a child")
	pressHarness(d, "s", "w", "q")
	assert.Equal(t, "swq", d.task.Value(), "action mnemonics are text while typing a task")
	pressHarness(d, "esc")
	assert.Nil(t, d.task, "Esc returns to the list instead of closing")
	pressHarness(d, "c")
	for _, r := range "fix it" {
		d.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	require.Contains(t, collectMsgs(pressHarness(d, "enter")), tea.Msg(messages.SpawnHarnessChildMsg{AgentName: "codex", ChildName: "coder", Task: "fix it"}))
}

func TestHarnessPickerEmptyAndResponsive(t *testing.T) {
	empty := testHarnessPicker(t, HarnessPickerConfig{Options: []service.HarnessOption{}})
	assert.Contains(t, ansi.Strip(empty.View()), "No harnesses in this session's team")
	assert.Nil(t, pressHarness(empty, "enter"))

	for _, size := range [][2]int{{40, 14}, {80, 24}, {160, 50}} {
		d := testHarnessPicker(t, HarnessPickerConfig{PickDirectory: true})
		d.SetSize(size[0], size[1])
		for _, line := range strings.Split(d.View(), "\n") {
			require.LessOrEqual(t, lipgloss.Width(line), size[0])
		}
		require.LessOrEqual(t, lipgloss.Height(d.View()), size[1])
	}
}

func TestAgentWorkingDirPickerSpawnsTheChosenHarness(t *testing.T) {
	d := NewAgentWorkingDirPickerDialog(t.Context(), nil, []string{"/elsewhere"}, nil, t.TempDir(), "codex").(*workingDirPickerDialog)
	d.SetSize(100, 30)
	assert.Contains(t, ansi.Strip(d.View()), "Workspace for codex")
	d.section, d.pinnedSelected = sectionPinned, 0
	require.Contains(t, collectMsgs(d.handleSelection()), tea.Msg(messages.SpawnSessionMsg{WorkingDir: "/elsewhere", AgentName: "codex"}))
}
