//go:build darwin || linux

package kit_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"
)

// task kit:acp-smoke builds the current CLI. Exercise the real lifecycle and
// stdio bridge without installing the kit, publishing a port or calling a model.
func TestKitACPStdio(t *testing.T) {
	binary := os.Getenv("KIT_TEST_BINARY")
	if binary == "" {
		t.Skip("run task kit:acp-smoke to test the built binary")
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	workspace := filepath.Join(home, "workspace")
	alias := filepath.Join(home, "assigned-workspace")
	subdir := filepath.Join(workspace, "subproject")
	state := filepath.Join(home, "private state")
	require.NoError(t, os.MkdirAll(subdir, 0o700))
	require.NoError(t, os.Symlink(workspace, alias))
	binary, err = filepath.EvalSymlinks(binary)
	require.NoError(t, err)
	binary, err = filepath.Abs(binary)
	require.NoError(t, err)
	require.NoError(t, os.Symlink(binary, filepath.Join(home, "docker-agent")))
	const team = "test team.yaml"
	require.NoError(t, os.WriteFile(filepath.Join(workspace, team), []byte("agents:\n  root:\n    model: openai/offline-test\n    instruction: Test agent\n"), 0o600))

	// Relocate the image paths into the fixture and isolate the listener.
	relocate := strings.NewReplacer("/opt/async-agent", home, "/home/agent/async-agent-sessions", filepath.Join(home, "sessions"),
		"--managed-api-listen-host 0.0.0.0", "--managed-api-listen-host 127.0.0.1", "--managed-api-listen-port 9182", "--managed-api-listen-port 0")
	for _, script := range []string{"start.sh", "acp.sh"} {
		raw, err := os.ReadFile(kitPath(t, script))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(home, script), []byte(relocate.Replace(string(raw))), 0o700))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	env := []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "WORKSPACE_DIR=" + alias,
		"ASYNC_AGENT_KIT_STATE_DIR=" + state, "ASYNC_AGENT_KIT_TEAM=" + team,
		"OPENAI_API_KEY=offline-fixture", "HTTP_PROXY=http://127.0.0.1:1", "HTTPS_PROXY=http://127.0.0.1:1", "NO_PROXY=127.0.0.1,localhost"}
	owner := exec.CommandContext(ctx, filepath.Join(home, "start.sh"), team, state, "", "off")
	owner.Dir, owner.Env = workspace, env
	require.NoError(t, owner.Start())
	t.Cleanup(func() { _ = owner.Wait() })

	bridge := exec.CommandContext(ctx, filepath.Join(home, "acp.sh"))
	bridge.Dir, bridge.Env = subdir, env
	in, err := bridge.StdinPipe()
	require.NoError(t, err)
	out, err := bridge.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, bridge.Start())
	t.Cleanup(func() {
		if bridge.ProcessState == nil {
			_ = bridge.Wait()
		}
	})
	client := acp.NewClientSideConnection(nil, in, out)
	init, err := client.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber})
	require.NoError(t, err)
	require.Equal(t, acp.ProtocolVersion(acp.ProtocolVersionNumber), init.ProtocolVersion)
	require.NotNil(t, init.AgentCapabilities.SessionCapabilities.List)
	created, err := client.NewSession(ctx, acp.NewSessionRequest{Cwd: subdir, McpServers: []acp.McpServer{}})
	require.NoError(t, err)
	listed, err := client.ListSessions(ctx, acp.ListSessionsRequest{})
	require.NoError(t, err)
	require.Len(t, listed.Sessions, 1)
	require.Equal(t, created.SessionId, listed.Sessions[0].SessionId)
	require.Equal(t, subdir, listed.Sessions[0].Cwd)
	require.NoError(t, in.Close())
	select {
	case <-ctx.Done():
		t.Fatal("ACP bridge did not exit on stdin EOF")
	case <-client.Done():
	}
	require.NoError(t, bridge.Wait())

	// The non-ACP client sees the same history after the bridge disconnects.
	list := exec.CommandContext(ctx, binary, "sessions", "list", "--managed-api", "--managed-api-attach", "--managed-api-state-dir", state, "--quiet")
	list.Dir, list.Env = workspace, env
	raw, err := list.Output()
	require.NoError(t, err)
	require.Equal(t, string(created.SessionId), strings.TrimSpace(string(raw)))
}
