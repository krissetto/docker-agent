package latest

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestACPHarnessValidation(t *testing.T) {
	t.Parallel()
	for _, preset := range ACPPresetNames() {
		cfg := &HarnessConfig{Type: "acp", Preset: preset}
		require.NoError(t, (&AgentConfig{Harness: cfg}).validateHarness())
		require.Equal(t, "acp/"+preset, cfg.Identity())
	}
	cfg := &HarnessConfig{Type: "acp", Command: "adapter", Args: []string{"one argument", ""}}
	require.NoError(t, (&AgentConfig{Harness: cfg}).validateHarness())
	require.Equal(t, "acp/custom", cfg.Identity())
	for _, h := range []HarnessConfig{
		{Type: "acp"}, {Type: "acp", Command: "   "}, {Type: "acp", Command: "foo\x00bar"}, {Type: "acp", Command: "./adapter"}, {Type: "acp", Command: "binary", Args: []string{"a\x00b"}},
		{Type: "acp", Preset: "codex", Command: "binary"}, {Type: "acp", Preset: "codex", Args: []string{"arg"}}, {Type: "acp", Preset: "pi"},
		{Type: "acp", Preset: "codex", Model: "ignored"}, {Type: "acp", Preset: "claude-code", Effort: "low"}, {Type: "acp", Preset: "opencode", Thinking: true}, {Type: "acp", Preset: "opencode", Agent: "plan"},
		{Type: "codex", Preset: "codex"}, {Type: "opencode", Command: "binary"}, {Type: "claude-code", Args: []string{}},
	} {
		require.Error(t, (&AgentConfig{Harness: &h}).validateHarness(), "%#v", h)
	}
	require.Error(t, (&AgentConfig{Harness: cfg, Model: "ignored"}).validateHarness())
}
