package e2e_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/cmd/root"
)

// The adapter is a real subprocess using the same Go test executable, not an
// event injection or vendor CLI. Its stdout is exclusively the ACP transport.
func TestACPCLIAdapter(t *testing.T) {
	if !slices.Contains(os.Args, "--acp-cli-test-peer") {
		t.Skip("subprocess helper")
	}
	peer := &cliACPAdapter{ready: make(chan struct{})}
	peer.conn = acp.NewAgentSideConnection(peer, os.Stdout, os.Stdin)
	close(peer.ready)
	<-peer.conn.Done()
	os.Exit(0)
}

type cliACPAdapter struct {
	acp.Agent // Only the advertised methods should ever be called.
	ready     chan struct{}
	conn      *acp.AgentSideConnection
}

func (p *cliACPAdapter) Initialize(context.Context, acp.InitializeRequest) (acp.InitializeResponse, error) {
	<-p.ready
	return acp.InitializeResponse{ProtocolVersion: acp.ProtocolVersionNumber}, nil
}
func (*cliACPAdapter) NewSession(_ context.Context, req acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return acp.NewSessionResponse{}, err
	}
	if req.Cwd != cwd {
		return acp.NewSessionResponse{}, errors.New("process directory differs from session directory")
	}
	return acp.NewSessionResponse{SessionId: "test-conversation"}, nil
}
func (p *cliACPAdapter) Prompt(ctx context.Context, req acp.PromptRequest) (acp.PromptResponse, error) {
	if req.SessionId != "test-conversation" {
		return acp.PromptResponse{}, errors.New("unexpected session")
	}
	resp, err := p.conn.RequestPermission(ctx, acp.RequestPermissionRequest{SessionId: req.SessionId, ToolCall: acp.ToolCallUpdate{ToolCallId: "edit1", Kind: acp.Ptr(acp.ToolKindEdit), Title: acp.Ptr("Edit fixture")}, Options: []acp.PermissionOption{
		{Kind: acp.PermissionOptionKindAllowAlways, Name: "Remember", OptionId: "persistent"},
		{Kind: acp.PermissionOptionKindRejectOnce, Name: "Deny", OptionId: "no"},
		{Kind: acp.PermissionOptionKindAllowOnce, Name: "Allow once", OptionId: "yes"},
	}})
	if err != nil {
		return acp.PromptResponse{}, err
	}
	id := "cancelled"
	if resp.Outcome.Selected != nil {
		id = string(resp.Outcome.Selected.OptionId)
	}
	err = p.conn.SessionUpdate(ctx, acp.SessionNotification{SessionId: req.SessionId, Update: acp.UpdateAgentMessageText("adapter received decision: " + id)})
	return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, err
}

func TestExec_ACPHarnessPermission(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DOCKER_CLI_PLUGIN_ORIGINAL_CLI_COMMAND", "")
	exe, err := os.Executable()
	require.NoError(t, err)
	config := filepath.Join(t.TempDir(), "agent.yaml")
	require.NoError(t, os.WriteFile(config, fmt.Appendf(nil, `agents:
  root:
    description: Test ACP client through CLI startup and the session owner
    harness:
      type: acp
      command: %q
      args: ["-test.run=^TestACPCLIAdapter$", "--", "--acp-cli-test-peer"]
`, exe), 0o600))
	for _, tc := range []struct{ policy, expected string }{{"strict", "no"}, {"autonomous", "yes"}} {
		t.Run(tc.policy, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			var out bytes.Buffer
			err := root.Execute(ctx, strings.NewReader(""), &out, io.Discard, "run", "--exec", "--json", "--safety", tc.policy, "--session-db", filepath.Join(t.TempDir(), "sessions.db"), config, "Do the fixture task.")
			require.NoError(t, err)
			require.Contains(t, out.String(), "adapter received decision: "+tc.expected)
			require.NotContains(t, out.String(), "adapter received decision: persistent")
		})
	}
}
