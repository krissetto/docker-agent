package codingharness

import (
	"errors"
	"io/fs"
	"path/filepath"
	"testing"

	acp "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/harness"
)

func TestACPMissingAdapterDiagnostic(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	p, err := Factory(&latest.HarnessConfig{Type: "acp", Preset: "codex"})
	require.NoError(t, err)
	_, err = p.(harness.SessionOpener).Open(t.Context(), harness.OpenRequest{WorkingDir: t.TempDir()})
	require.ErrorContains(t, err, "codex-acp")
	require.ErrorContains(t, err, "install")
	require.ErrorContains(t, err, "harness.command")
	p, err = Factory(&latest.HarnessConfig{Type: "acp", Command: filepath.Join(t.TempDir(), "private-binary-path")})
	require.NoError(t, err)
	_, err = p.(harness.SessionOpener).Open(t.Context(), harness.OpenRequest{WorkingDir: t.TempDir()})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private-binary-path")
	require.True(t, errors.Is(err, fs.ErrNotExist))
}

func TestACPAuthenticationDiagnostic(t *testing.T) {
	err := safeACPError("ACP prompt", acp.NewAuthRequired(map[string]any{"details": "must not display"}))
	require.ErrorContains(t, err, "authenticate")
	require.NotContains(t, err.Error(), "must not display")
}
