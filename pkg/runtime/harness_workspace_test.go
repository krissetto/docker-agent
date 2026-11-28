package runtime

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/session"
)

func TestACPWorkspaceNeverFallsBackToRuntimeOrProcess(t *testing.T) {
	t.Parallel()
	cfg := &latest.HarnessConfig{Type: "acp", Preset: "codex"}
	a := agent.New("coder", "", agent.WithHarness(cfg))
	r := &LocalRuntime{workingDir: t.TempDir()}
	for _, dir := range []string{"", "relative/path"} {
		binding := r.harnessBindingFor(t.Context(), session.New(session.WithWorkingDir(dir)), a, cfg)
		require.ErrorIs(t, binding.err, session.ErrWorkingDirUnavailable)
		require.Empty(t, binding.workingDir)
	}
}
