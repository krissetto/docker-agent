package codingharness

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/harness"
)

func TestACPPresetResolutionAndFactory(t *testing.T) {
	t.Parallel()

	for _, preset := range latest.ACPPresetNames() {
		p, err := Factory(&latest.HarnessConfig{Type: TypeACP, Preset: preset})
		require.NoError(t, err, "preset %q", preset)
		require.Equal(t, "acp/"+preset, p.Name())
		_, ok := p.(harness.SessionOpener)
		require.True(t, ok, "acp provider must implement harness.SessionOpener")
	}

	custom, err := Factory(&latest.HarnessConfig{
		Type:    TypeACP,
		Command: "/usr/local/bin/my-secret-adapter",
		Args:    []string{"--token=supersecret"},
	})
	require.NoError(t, err)
	require.Equal(t, "acp/custom", custom.Name())
	require.NotContains(t, custom.Name(), "my-secret-adapter")
	require.NotContains(t, custom.Name(), "supersecret")

	// Bare Run/Resume on ACP provider should require a session host & working directory.
	require.ErrorContains(t, custom.Run(t.Context(), "hi", nil), "session host")
	require.ErrorContains(t, custom.Resume(t.Context(), "s1", "hi", nil), "session host")

	// Open rejects missing or relative WorkingDir.
	opener := custom.(harness.SessionOpener)
	_, err = opener.Open(t.Context(), harness.OpenRequest{})
	require.Error(t, err)
	_, err = opener.Open(t.Context(), harness.OpenRequest{WorkingDir: "relative/path"})
	require.Error(t, err)

	// Invalid configs fail via ValidateACP.
	for _, cfg := range []*latest.HarnessConfig{
		{Type: TypeACP},
		{Type: TypeACP, Preset: "unknown"},
		{Type: TypeACP, Preset: "codex", Args: []string{"--extra"}},
		{Type: TypeACP, Preset: "codex", Command: "codex-acp"},
	} {
		_, err := Factory(cfg)
		require.Error(t, err, "expected error for %#v", cfg)
	}
}

func TestBoundedStderrDiagnosticNeverLeaksRawContent(t *testing.T) {
	t.Parallel()

	b := newBoundedStderr(64)
	secret := "sk-live-SUPER-SECRET-TOKEN-12345"
	_, err := b.Write([]byte("Error: authentication required for " + secret + "\n"))
	require.NoError(t, err)

	diag := b.Diagnostic()
	require.Contains(t, diag, "authentication failure")
	require.NotContains(t, diag, secret)

	// Overflow beyond maxBytes triggers truncation metadata without leaking content.
	_, err = b.Write([]byte(strings.Repeat("x", 200) + "permission denied " + secret))
	require.NoError(t, err)
	diag = b.Diagnostic()
	require.Contains(t, diag, "permission denied")
	require.Contains(t, diag, "truncated")
	require.NotContains(t, diag, secret)
}

// pipeTransport connects acpProvider directly to an in-process acp.AgentSideConnection.
type pipeTransport struct {
	clientToAgentW *io.PipeWriter
	agentToClientR *io.PipeReader
	done           chan struct{}
	closeOnce      sync.Once
}

func newPipeACPProvider(t *testing.T, agent acp.Agent) (*acpProvider, *acp.AgentSideConnection) {
	t.Helper()

	c2aR, c2aW := io.Pipe()
	a2cR, a2cW := io.Pipe()

	agentConn := acp.NewAgentSideConnection(agent, a2cW, c2aR)
	agentConn.SetLogger(slog.New(slog.DiscardHandler))
	if setter, ok := agent.(interface{ SetAgentConnection(*acp.AgentSideConnection) }); ok {
		setter.SetAgentConnection(agentConn)
	}

	tr := &pipeTransport{
		clientToAgentW: c2aW,
		agentToClientR: a2cR,
		done:           make(chan struct{}),
	}
	go func() {
		<-agentConn.Done()
		close(tr.done)
	}()

	p := &acpProvider{
		spec: acpCommandSpec{Name: "acp/test", Command: "test"},
		open: func(_ context.Context, _ acpCommandSpec, _ string) (acpTransport, error) {
			return tr, nil
		},
	}
	return p, agentConn
}

func (p *pipeTransport) PeerInput() io.Writer     { return p.clientToAgentW }
func (p *pipeTransport) PeerOutput() io.Reader    { return p.agentToClientR }
func (p *pipeTransport) Done() <-chan struct{}    { return p.done }
func (p *pipeTransport) StderrDiagnostic() string { return "" }
func (p *pipeTransport) Close(_ context.Context) error {
	p.closeOnce.Do(func() {
		_ = p.clientToAgentW.Close()
		_ = p.agentToClientR.Close()
	})
	return nil
}

type fakeACPAgent struct {
	conn *acp.AgentSideConnection

	protoVersion    acp.ProtocolVersion
	caps            acp.AgentCapabilities
	initCapsSeen    acp.ClientCapabilities
	resumedID       string
	loadedID        string
	closedID        string
	replayOnLoad    bool
	onPrompt        func(ctx context.Context, conn *acp.AgentSideConnection, req acp.PromptRequest) (acp.PromptResponse, error)
	cancelCount     atomic.Int32
	onCancel        func()
	mu              sync.Mutex
}

func (a *fakeACPAgent) SetAgentConnection(c *acp.AgentSideConnection) { a.conn = c }

func (a *fakeACPAgent) Initialize(_ context.Context, params acp.InitializeRequest) (acp.InitializeResponse, error) {
	a.mu.Lock()
	a.initCapsSeen = params.ClientCapabilities
	v := a.protoVersion
	if v == 0 {
		v = acp.ProtocolVersionNumber
	}
	caps := a.caps
	a.mu.Unlock()
	return acp.InitializeResponse{
		ProtocolVersion:   v,
		AgentCapabilities: caps,
	}, nil
}

func (a *fakeACPAgent) Authenticate(_ context.Context, _ acp.AuthenticateRequest) (acp.AuthenticateResponse, error) {
	return acp.AuthenticateResponse{}, nil
}

func (a *fakeACPAgent) NewSession(_ context.Context, _ acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	return acp.NewSessionResponse{SessionId: "sess-1"}, nil
}

func (a *fakeACPAgent) ResumeSession(_ context.Context, params acp.ResumeSessionRequest) (acp.ResumeSessionResponse, error) {
	a.mu.Lock()
	a.resumedID = string(params.SessionId)
	a.mu.Unlock()
	return acp.ResumeSessionResponse{}, nil
}

func (a *fakeACPAgent) LoadSession(ctx context.Context, params acp.LoadSessionRequest) (acp.LoadSessionResponse, error) {
	a.mu.Lock()
	a.loadedID = string(params.SessionId)
	replay := a.replayOnLoad
	a.mu.Unlock()
	if replay {
		_ = a.conn.SessionUpdate(ctx, acp.SessionNotification{
			SessionId: params.SessionId,
			Update:    acp.UpdateAgentMessageText("replayed history should be dropped"),
		})
	}
	return acp.LoadSessionResponse{}, nil
}

func (a *fakeACPAgent) CloseSession(_ context.Context, params acp.CloseSessionRequest) (acp.CloseSessionResponse, error) {
	a.mu.Lock()
	a.closedID = string(params.SessionId)
	a.mu.Unlock()
	return acp.CloseSessionResponse{}, nil
}

func (a *fakeACPAgent) Prompt(ctx context.Context, params acp.PromptRequest) (acp.PromptResponse, error) {
	if a.onPrompt != nil {
		return a.onPrompt(ctx, a.conn, params)
	}
	return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
}

func (a *fakeACPAgent) Cancel(_ context.Context, _ acp.CancelNotification) error {
	a.cancelCount.Add(1)
	if a.onCancel != nil {
		a.onCancel()
	}
	return nil
}

func (a *fakeACPAgent) SetSessionMode(_ context.Context, _ acp.SetSessionModeRequest) (acp.SetSessionModeResponse, error) {
	return acp.SetSessionModeResponse{}, nil
}

func (a *fakeACPAgent) ListSessions(_ context.Context, _ acp.ListSessionsRequest) (acp.ListSessionsResponse, error) {
	return acp.ListSessionsResponse{}, nil
}

func (a *fakeACPAgent) Logout(_ context.Context, _ acp.LogoutRequest) (acp.LogoutResponse, error) {
	return acp.LogoutResponse{}, nil
}

func (a *fakeACPAgent) SetSessionConfigOption(_ context.Context, _ acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	return acp.SetSessionConfigOptionResponse{}, nil
}

func TestACPPipe_FullTurnEventsPermissionsAndCloseSession(t *testing.T) {
	t.Parallel()

	var permOutcome acp.RequestPermissionOutcome
	var fsErr error

	agent := &fakeACPAgent{
		caps: acp.AgentCapabilities{
			SessionCapabilities: acp.SessionCapabilities{
				Close: &acp.SessionCloseCapabilities{},
			},
		},
		onPrompt: func(ctx context.Context, conn *acp.AgentSideConnection, req acp.PromptRequest) (acp.PromptResponse, error) {
			// Mismatched session ID update must be ignored.
			_ = conn.SessionUpdate(ctx, acp.SessionNotification{
				SessionId: "wrong-session",
				Update:    acp.UpdateAgentMessageText("WRONG"),
			})

			// Client FS RPC must be rejected with method not found.
			_, fsErr = conn.ReadTextFile(ctx, acp.ReadTextFileRequest{
				SessionId: req.SessionId,
				Path:      "/etc/passwd",
			})

			// Request permission with allow_once and allow_always.
			permResp, err := conn.RequestPermission(ctx, acp.RequestPermissionRequest{
				SessionId: req.SessionId,
				ToolCall: acp.ToolCallUpdate{
					ToolCallId: "tc-1",
				},
				Options: []acp.PermissionOption{
					{OptionId: "opt-always", Kind: acp.PermissionOptionKindAllowAlways, Name: "Always"},
					{OptionId: "opt-once", Kind: acp.PermissionOptionKindAllowOnce, Name: "Once"},
				},
			})
			if err != nil {
				return acp.PromptResponse{}, err
			}
			permOutcome = permResp.Outcome

			_ = conn.SessionUpdate(ctx, acp.SessionNotification{
				SessionId: req.SessionId,
				Update:    acp.UpdateAgentThoughtText("thinking..."),
			})
			_ = conn.SessionUpdate(ctx, acp.SessionNotification{
				SessionId: req.SessionId,
				Update:    acp.StartToolCall("tc-1", "read_file"),
			})
			_ = conn.SessionUpdate(ctx, acp.SessionNotification{
				SessionId: req.SessionId,
				Update:    acp.UpdateToolCall("tc-1", acp.WithUpdateStatus(acp.ToolCallStatusCompleted), acp.WithUpdateRawOutput("ok")),
			})
			_ = conn.SessionUpdate(ctx, acp.SessionNotification{
				SessionId: req.SessionId,
				Update:    acp.UpdateAgentMessageText("hello world"),
			})
			return acp.PromptResponse{
				StopReason: acp.StopReasonEndTurn,
				Usage:      &acp.Usage{InputTokens: 10, OutputTokens: 5},
			}, nil
		},
	}

	p, _ := newPipeACPProvider(t, agent)
	sess, err := p.Open(t.Context(), harness.OpenRequest{WorkingDir: t.TempDir()})
	require.NoError(t, err)
	require.Equal(t, "sess-1", sess.ID())
	require.False(t, agent.initCapsSeen.Fs.ReadTextFile)
	require.False(t, agent.initCapsSeen.Fs.WriteTextFile)
	require.False(t, agent.initCapsSeen.Terminal)

	var events []harness.Event
	err = sess.Prompt(t.Context(), "say hi", harness.TurnHost{
		Event: func(ev harness.Event) {
			events = append(events, ev)
		},
		RequestPermission: func(_ context.Context, req harness.PermissionRequest) (harness.PermissionDecision, error) {
			require.Equal(t, "tc-1", req.ToolID)
			return harness.AllowOnce, nil
		},
	})
	require.NoError(t, err)
	require.Error(t, fsErr)
	require.NotNil(t, permOutcome.Selected)
	require.Equal(t, acp.PermissionOptionId("opt-once"), permOutcome.Selected.OptionId)

	// Verify event types and that mismatched session update was dropped.
	var gotTypes []harness.EventType
	for _, ev := range events {
		gotTypes = append(gotTypes, ev.Type)
		require.NotEqual(t, "WRONG", ev.Text)
	}
	require.Equal(t, []harness.EventType{
		harness.EventReasoning,
		harness.EventToolCallStart,
		harness.EventToolResult,
		harness.EventText,
		harness.EventResult,
	}, gotTypes)
	last := events[len(events)-1]
	require.Equal(t, "hello world", last.Result)
	require.Equal(t, string(acp.StopReasonEndTurn), last.StopReason)
	require.NotNil(t, last.Usage)
	require.Equal(t, 10, last.Usage.InputTokens)

	// Close should issue CloseSession and close Done().
	require.NoError(t, sess.Close(t.Context()))
	require.Equal(t, "sess-1", agent.closedID)
	select {
	case <-sess.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Session.Done() did not close after Close()")
	}
}

func TestACPPipe_PermissionNoImplicitPermanentGrant(t *testing.T) {
	t.Parallel()

	var outcome acp.RequestPermissionOutcome
	agent := &fakeACPAgent{
		onPrompt: func(ctx context.Context, conn *acp.AgentSideConnection, req acp.PromptRequest) (acp.PromptResponse, error) {
			resp, err := conn.RequestPermission(ctx, acp.RequestPermissionRequest{
				SessionId: req.SessionId,
				ToolCall:  acp.ToolCallUpdate{ToolCallId: "tc-perm"},
				Options: []acp.PermissionOption{
					// Only allow_always is offered; AllowOnce must NOT select it.
					{OptionId: "opt-always", Kind: acp.PermissionOptionKindAllowAlways, Name: "Always"},
				},
			})
			if err != nil {
				return acp.PromptResponse{}, err
			}
			outcome = resp.Outcome
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		},
	}

	p, _ := newPipeACPProvider(t, agent)
	sess, err := p.Open(t.Context(), harness.OpenRequest{WorkingDir: t.TempDir()})
	require.NoError(t, err)
	defer sess.Close(t.Context())

	err = sess.Prompt(t.Context(), "go", harness.TurnHost{
		RequestPermission: func(_ context.Context, _ harness.PermissionRequest) (harness.PermissionDecision, error) {
			return harness.AllowOnce, nil
		},
	})
	require.NoError(t, err)
	require.NotNil(t, outcome.Cancelled, "AllowOnce must map to Cancelled when only allow_always is offered")
}

func TestACPPipe_CapabilityCheckedResumeAndLoadWithoutReplay(t *testing.T) {
	t.Parallel()

	t.Run("prefers ResumeSession when advertised", func(t *testing.T) {
		t.Parallel()
		agent := &fakeACPAgent{
			caps: acp.AgentCapabilities{
				LoadSession: true,
				SessionCapabilities: acp.SessionCapabilities{
					Resume: &acp.SessionResumeCapabilities{},
				},
			},
		}
		p, _ := newPipeACPProvider(t, agent)
		sess, err := p.Open(t.Context(), harness.OpenRequest{WorkingDir: t.TempDir(), ExternalID: "ext-1"})
		require.NoError(t, err)
		defer sess.Close(t.Context())
		require.Equal(t, "ext-1", agent.resumedID)
		require.Empty(t, agent.loadedID)
	})

	t.Run("uses LoadSession without replaying history", func(t *testing.T) {
		t.Parallel()
		agent := &fakeACPAgent{
			caps:         acp.AgentCapabilities{LoadSession: true},
			replayOnLoad: true,
		}
		p, _ := newPipeACPProvider(t, agent)
		sess, err := p.Open(t.Context(), harness.OpenRequest{WorkingDir: t.TempDir(), ExternalID: "ext-2"})
		require.NoError(t, err)
		defer sess.Close(t.Context())
		require.Equal(t, "ext-2", agent.loadedID)

		var got []harness.Event
		require.NoError(t, sess.Prompt(t.Context(), "next", harness.TurnHost{
			Event: func(ev harness.Event) { got = append(got, ev) },
		}))
		for _, ev := range got {
			require.NotContains(t, ev.Text, "replayed history")
		}
	})

	t.Run("fails when neither resume nor load is supported", func(t *testing.T) {
		t.Parallel()
		agent := &fakeACPAgent{}
		p, _ := newPipeACPProvider(t, agent)
		_, err := p.Open(t.Context(), harness.OpenRequest{WorkingDir: t.TempDir(), ExternalID: "ext-3"})
		require.ErrorContains(t, err, "does not support resuming or loading")
	})

	t.Run("rejects unsupported protocol version", func(t *testing.T) {
		t.Parallel()
		agent := &fakeACPAgent{protoVersion: 999}
		p, _ := newPipeACPProvider(t, agent)
		_, err := p.Open(t.Context(), harness.OpenRequest{WorkingDir: t.TempDir()})
		require.ErrorContains(t, err, "unsupported acp protocol version")
	})
}

func TestACPPipe_PromptCancellation(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	cancelled := make(chan struct{}, 1)
	agent := &fakeACPAgent{
		onPrompt: func(_ context.Context, _ *acp.AgentSideConnection, _ acp.PromptRequest) (acp.PromptResponse, error) {
			close(started)
			<-cancelled
			return acp.PromptResponse{StopReason: acp.StopReasonCancelled}, nil
		},
	}
	agent.onCancel = func() {
		select {
		case cancelled <- struct{}{}:
		default:
		}
	}

	p, _ := newPipeACPProvider(t, agent)
	sess, err := p.Open(t.Context(), harness.OpenRequest{WorkingDir: t.TempDir()})
	require.NoError(t, err)
	defer sess.Close(t.Context())

	promptCtx, cancel := context.WithCancel(t.Context())
	go func() {
		<-started
		cancel()
	}()

	err = sess.Prompt(promptCtx, "slow", harness.TurnHost{})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, int32(1), agent.cancelCount.Load(), "expected exactly one session/cancel")
}

func TestACPSubprocess_RealStdioAndCrashDiagnostics(t *testing.T) {
	t.Parallel()

	exe, err := os.Executable()
	require.NoError(t, err)

	t.Run("normal subprocess lifecycle", func(t *testing.T) {
		t.Parallel()
		p, err := Factory(&latest.HarnessConfig{
			Type:    TypeACP,
			Command: exe,
			Args:    []string{"-test.run=TestACPHelperProcess", "--", "ok"},
		})
		require.NoError(t, err)

		sess, err := p.(harness.SessionOpener).Open(t.Context(), harness.OpenRequest{WorkingDir: t.TempDir()})
		require.NoError(t, err)
		require.Equal(t, "subproc-sess-1", sess.ID())

		var gotResult string
		err = sess.Prompt(t.Context(), "ping", harness.TurnHost{
			Event: func(ev harness.Event) {
				if ev.Type == harness.EventResult {
					gotResult = ev.Result
				}
			},
		})
		require.NoError(t, err)
		require.Equal(t, "pong: ping", gotResult)

		require.NoError(t, sess.Close(t.Context()))
		select {
		case <-sess.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("Session.Done() did not close after subprocess Close()")
		}
	})

	t.Run("subprocess crash closes Done and classifies stderr without leaking secret", func(t *testing.T) {
		t.Parallel()
		p, err := Factory(&latest.HarnessConfig{
			Type:    TypeACP,
			Command: exe,
			Args:    []string{"-test.run=TestACPHelperProcess", "--", "crash-auth"},
		})
		require.NoError(t, err)

		_, err = p.(harness.SessionOpener).Open(t.Context(), harness.OpenRequest{WorkingDir: t.TempDir()})
		require.Error(t, err)
		require.Contains(t, err.Error(), "authentication failure")
		require.NotContains(t, err.Error(), "SECRET_SHOULD_NOT_LEAK")
	})
}

// TestACPHelperProcess is invoked as a subprocess by TestACPSubprocess_RealStdioAndCrashDiagnostics.
func TestACPHelperProcess(t *testing.T) {
	var mode string
	for i, arg := range os.Args {
		if arg == "--" && i+1 < len(os.Args) {
			mode = os.Args[i+1]
			break
		}
	}
	if mode == "" {
		return
	}

	switch mode {
	case "crash-auth":
		fmt.Fprintln(os.Stderr, "fatal: not logged in (token=SECRET_SHOULD_NOT_LEAK)")
		os.Exit(1)
	case "ok":
		agent := &fakeACPAgent{
			onPrompt: func(ctx context.Context, conn *acp.AgentSideConnection, req acp.PromptRequest) (acp.PromptResponse, error) {
				var msg string
				if len(req.Prompt) > 0 && req.Prompt[0].Text != nil {
					msg = req.Prompt[0].Text.Text
				}
				_ = conn.SessionUpdate(ctx, acp.SessionNotification{
					SessionId: req.SessionId,
					Update:    acp.UpdateAgentMessageText("pong: " + msg),
				})
				return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
			},
		}
		conn := acp.NewAgentSideConnection(&subprocAgent{fakeACPAgent: agent}, os.Stdout, os.Stdin)
		conn.SetLogger(slog.New(slog.DiscardHandler))
		agent.SetAgentConnection(conn)
		<-conn.Done()
		os.Exit(0)
	}
}

type subprocAgent struct {
	*fakeACPAgent
}

func (s *subprocAgent) NewSession(_ context.Context, _ acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	return acp.NewSessionResponse{SessionId: "subproc-sess-1"}, nil
}

func TestACPPipe_RedactsJSONRPCErrorMessage(t *testing.T) {
	t.Parallel()

	secret := "TOP_SECRET_JSONRPC_TOKEN_999"
	agent := &fakeACPAgent{
		onPrompt: func(_ context.Context, _ *acp.AgentSideConnection, _ acp.PromptRequest) (acp.PromptResponse, error) {
			return acp.PromptResponse{}, acp.NewInternalError("upstream failed with " + secret)
		},
	}

	p, _ := newPipeACPProvider(t, agent)
	sess, err := p.Open(t.Context(), harness.OpenRequest{WorkingDir: t.TempDir()})
	require.NoError(t, err)
	defer sess.Close(t.Context())

	err = sess.Prompt(t.Context(), "trigger error", harness.TurnHost{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "acp prompt failed")
	require.Contains(t, err.Error(), "rpc error code -32603")
	require.NotContains(t, err.Error(), secret)
}

func TestACPPipe_ToolCallArgsMergedAndNoFakeSuccess(t *testing.T) {
	t.Parallel()

	agent := &fakeACPAgent{
		onPrompt: func(ctx context.Context, conn *acp.AgentSideConnection, req acp.PromptRequest) (acp.PromptResponse, error) {
			_ = conn.SessionUpdate(ctx, acp.SessionNotification{
				SessionId: req.SessionId,
				Update:    acp.StartToolCall("tc-args", "shell", acp.WithStartRawInput(map[string]any{"cmd": "ls"})),
			})
			_ = conn.SessionUpdate(ctx, acp.SessionNotification{
				SessionId: req.SessionId,
				Update: acp.UpdateToolCall("tc-args",
					acp.WithUpdateTitle("shell (refined)"),
					acp.WithUpdateRawInput(map[string]any{"cmd": "ls -la"}),
					acp.WithUpdateStatus(acp.ToolCallStatusInProgress),
				),
			})
			// Deliberately do not send a Completed status; no fake EventToolResult may be emitted.
			return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
		},
	}

	p, _ := newPipeACPProvider(t, agent)
	sess, err := p.Open(t.Context(), harness.OpenRequest{WorkingDir: t.TempDir()})
	require.NoError(t, err)
	defer sess.Close(t.Context())

	var events []harness.Event
	require.NoError(t, sess.Prompt(t.Context(), "run", harness.TurnHost{
		Event: func(ev harness.Event) { events = append(events, ev) },
	}))

	var toolCalls []harness.Event
	for _, ev := range events {
		require.NotEqual(t, harness.EventToolResult, ev.Type, "must not emit fake EventToolResult on incomplete tool call")
		if ev.Type == harness.EventToolCall {
			toolCalls = append(toolCalls, ev)
		}
	}
	require.Len(t, toolCalls, 2)
	require.Equal(t, "shell", toolCalls[0].ToolName)
	require.JSONEq(t, `{"cmd":"ls"}`, toolCalls[0].ToolArgs)
	require.Equal(t, "shell (refined)", toolCalls[1].ToolName)
	require.JSONEq(t, `{"cmd":"ls -la"}`, toolCalls[1].ToolArgs)
}
