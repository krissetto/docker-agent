package kit_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestKitSpecAndDaemonLaunch(t *testing.T) {
	sandboxesDir := os.Getenv("SANDBOXES_DIR")
	if sandboxesDir == "" {
		t.Skip("SANDBOXES_DIR not set; skipping real sandboxlib/kit and daemon kitlaunch.Build validation")
	}

	script, err := filepath.Abs(filepath.Join("testdata", "validate-kit.go"))
	require.NoError(t, err)
	kitDir, err := filepath.Abs(kitPath(t, "."))
	require.NoError(t, err)

	cmd := exec.CommandContext(t.Context(), "go", "-C", sandboxesDir, "run", "-mod=vendor", script, kitDir)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
}
