package codingharness

import (
	"context"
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

func TestACPPermissionUsesToolPatchAndUnambiguousOption(t *testing.T) {
	turn := newACPTurn(t.Context(), "sid", harness.TurnHost{})
	update := acp.StartToolCall("edit", "Update document", acp.WithStartKind(acp.ToolKindEdit), acp.WithStartRawInput(map[string]string{"path": "notes"}))
	turn.handleSessionUpdate(update)
	var got harness.PermissionRequest
	turn.host.RequestPermission = func(_ context.Context, r harness.PermissionRequest) (harness.PermissionDecision, error) {
		got = r
		return harness.AllowOnce, nil
	}
	client := &acpClient{}
	client.setTurn(turn)
	option := acp.PermissionOption{OptionId: "opaque", Kind: acp.PermissionOptionKindAllowOnce}
	req := acp.RequestPermissionRequest{SessionId: "sid", ToolCall: acp.ToolCallUpdate{ToolCallId: "edit"}, Options: []acp.PermissionOption{option}}
	resp, err := client.RequestPermission(t.Context(), req)
	require.NoError(t, err)
	require.NotNil(t, resp.Outcome.Selected)
	require.Equal(t, option.OptionId, resp.Outcome.Selected.OptionId)
	require.Equal(t, harness.PermissionRequest{ToolID: "edit", Title: "Update document", Kind: "edit", Arguments: `{"path":"notes"}`}, got)
	req.Options = append(req.Options, acp.PermissionOption{OptionId: option.OptionId, Kind: acp.PermissionOptionKindAllowAlways})
	resp, err = client.RequestPermission(t.Context(), req)
	require.NoError(t, err)
	require.Nil(t, resp.Outcome.Selected)
}
