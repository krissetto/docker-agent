package codingharness

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/harness"
	"github.com/docker/docker-agent/pkg/version"
)

const (
	acpCloseEOFGrace    = 2 * time.Second
	acpCloseTermGrace   = 2 * time.Second
	acpCloseSessTimeout = 2 * time.Second
	acpCancelTimeout    = 2 * time.Second
	acpHandshakeTimeout = 30 * time.Second
)

// acpTransport abstracts the stdio stream and lifecycle of an ACP agent peer
// so both real subprocesses and in-memory SDK pipe tests use the exact same
// client and session machinery.
type acpTransport interface {
	PeerInput() io.Writer
	PeerOutput() io.Reader
	Done() <-chan struct{}
	StderrDiagnostic() string
	Close(ctx context.Context) error
}

type acpTransportOpener func(ctx context.Context, spec acpCommandSpec, workingDir string) (acpTransport, error)

// acpProvider implements harness.Provider and harness.SessionOpener for ACP agents.
type acpProvider struct {
	spec acpCommandSpec
	open acpTransportOpener
}

var (
	_ harness.Provider      = (*acpProvider)(nil)
	_ harness.SessionOpener = (*acpProvider)(nil)
)

func newACPProvider(cfg *latest.HarnessConfig) (*acpProvider, error) {
	spec, err := resolveACPCommand(cfg)
	if err != nil {
		return nil, err
	}
	return &acpProvider{
		spec: spec,
		open: startACPSubprocess,
	}, nil
}

func (p *acpProvider) Name() string {
	return p.spec.Name
}

func (p *acpProvider) Run(_ context.Context, _ string, _ func(harness.Event)) error {
	return errors.New("acp harness requires a session host and working directory")
}

func (p *acpProvider) Resume(_ context.Context, _, _ string, _ func(harness.Event)) error {
	return errors.New("acp harness requires a session host and working directory")
}

func (p *acpProvider) Open(ctx context.Context, req harness.OpenRequest) (harness.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, acpHandshakeTimeout)
	defer cancel()
	cwd, err := validateWorkingDir(req.WorkingDir)
	if err != nil {
		return nil, err
	}

	transport, err := p.open(ctx, p.spec, cwd)
	if err != nil {
		return nil, err
	}

	client := &acpClient{}
	gate := &gatedReader{r: transport.PeerOutput(), ready: make(chan struct{})}
	conn := acp.NewClientSideConnection(client, transport.PeerInput(), gate)
	conn.SetLogger(slog.New(slog.DiscardHandler))
	close(gate.ready)

	sess := &acpSession{
		transport: transport,
		conn:      conn,
		client:    client,
		done:      make(chan struct{}),
	}

	cleanupOnError := func(cause error) error {
		closeCtx, cancel := context.WithTimeout(context.Background(), acpCloseEOFGrace+acpCloseTermGrace)
		defer cancel()
		_ = sess.Close(closeCtx)
		return sess.decorateError(cause)
	}

	initResp, err := conn.Initialize(ctx, acp.InitializeRequest{
		ProtocolVersion: acp.ProtocolVersionNumber,
		ClientInfo: &acp.Implementation{
			Name:    version.AppName,
			Version: version.Version,
		},
		// Explicitly advertise no client filesystem or terminal capabilities.
		ClientCapabilities: acp.ClientCapabilities{},
	})
	if err != nil {
		return nil, cleanupOnError(safeACPError("acp initialize", err))
	}
	if initResp.ProtocolVersion != acp.ProtocolVersionNumber {
		return nil, cleanupOnError(fmt.Errorf("unsupported acp protocol version %d (expected %d)", initResp.ProtocolVersion, acp.ProtocolVersionNumber))
	}
	sess.canCloseSession = initResp.AgentCapabilities.SessionCapabilities.Close != nil

	if req.ExternalID != "" {
		caps := initResp.AgentCapabilities
		switch {
		case caps.SessionCapabilities.Resume != nil:
			if _, err := conn.ResumeSession(ctx, acp.ResumeSessionRequest{
				SessionId:  acp.SessionId(req.ExternalID),
				Cwd:        cwd,
				McpServers: []acp.McpServer{},
			}); err != nil {
				return nil, cleanupOnError(safeACPError("acp resume session", err))
			}
			sess.id = req.ExternalID
		case caps.LoadSession:
			// client.activeTurn is nil during Open, so any historical SessionUpdate
			// notifications replayed during LoadSession are dropped.
			if _, err := conn.LoadSession(ctx, acp.LoadSessionRequest{
				SessionId:  acp.SessionId(req.ExternalID),
				Cwd:        cwd,
				McpServers: []acp.McpServer{},
			}); err != nil {
				return nil, cleanupOnError(safeACPError("acp load session", err))
			}
			sess.id = req.ExternalID
		default:
			return nil, cleanupOnError(fmt.Errorf("acp agent does not support resuming or loading session %q", req.ExternalID))
		}
	} else {
		newResp, err := conn.NewSession(ctx, acp.NewSessionRequest{
			Cwd:        cwd,
			McpServers: []acp.McpServer{},
		})
		if err != nil {
			return nil, cleanupOnError(safeACPError("acp new session", err))
		}
		if newResp.SessionId == "" {
			return nil, cleanupOnError(errors.New("acp new session returned empty session ID"))
		}
		sess.id = string(newResp.SessionId)
	}

	// Watch connection and transport lifecycle so Session.Done() closes on crash or teardown.
	go func() {
		select {
		case <-conn.Done():
		case <-transport.Done():
		case <-sess.done:
			return
		}
		sess.markDone()
	}()

	return sess, nil
}

func validateWorkingDir(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" || !filepath.IsAbs(dir) {
		return "", errors.New("acp session requires an absolute working directory")
	}
	return filepath.Clean(dir), nil
}

// safeACPError redacts peer-supplied JSON-RPC error messages and data down to
// operation + numeric code so secrets in peer errors cannot leak.
func safeACPError(op string, err error) error {
	if err == nil {
		return nil
	}
	var reqErr *acp.RequestError
	if errors.As(err, &reqErr) {
		if reqErr.Code == acp.NewAuthRequired(nil).Code {
			return fmt.Errorf("%s: authenticate the ACP adapter on the execution host and retry", op)
		}
		return fmt.Errorf("%s failed (rpc error code %d)", op, reqErr.Code)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s failed: %w", op, err)
	}
	return fmt.Errorf("%s failed: transport error", op)
}

type acpSession struct {
	transport       acpTransport
	conn            *acp.ClientSideConnection
	client          *acpClient
	id              string
	canCloseSession bool

	turnMu    sync.Mutex
	doneOnce  sync.Once
	done      chan struct{}
	closeOnce sync.Once
	closeErr  error
}

func (s *acpSession) ID() string {
	return s.id
}

func (s *acpSession) Done() <-chan struct{} {
	return s.done
}

func (s *acpSession) markDone() {
	s.doneOnce.Do(func() {
		close(s.done)
	})
}

func (s *acpSession) Close(ctx context.Context) error {
	s.closeOnce.Do(func() {
		s.client.clearTurn()

		if s.canCloseSession && s.id != "" {
			select {
			case <-s.done:
			default:
				closeSessCtx, cancel := context.WithTimeout(ctx, acpCloseSessTimeout)
				closeDone := make(chan struct{})
				go func() {
					defer close(closeDone)
					_, _ = s.conn.CloseSession(closeSessCtx, acp.CloseSessionRequest{
						SessionId: acp.SessionId(s.id),
					})
				}()
				select {
				case <-closeDone:
				case <-closeSessCtx.Done():
				}
				cancel()
			}
		}

		s.closeErr = s.transport.Close(ctx)
		s.markDone()
	})
	return s.closeErr
}

func (s *acpSession) Prompt(ctx context.Context, prompt string, host harness.TurnHost) error {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()

	select {
	case <-s.done:
		return s.decorateError(errors.New("acp session is closed"))
	default:
	}

	turnCtx, cancelTurn := context.WithCancel(ctx)
	turn := newACPTurn(turnCtx, s.id, host)
	s.client.setTurn(turn)
	defer func() {
		turn.expire()
		s.client.clearTurnIf(turn)
		cancelTurn()
	}()

	// Use a detached context for the SDK Prompt RPC so the SDK does NOT emit a
	// second implicit session/cancel when ctx is cancelled; we send exactly one
	// explicit Cancel notification below.
	rpcCtx, cancelRPC := context.WithCancel(context.Background())
	defer cancelRPC()

	type promptOutcome struct {
		resp acp.PromptResponse
		err  error
	}
	outcomeCh := make(chan promptOutcome, 1)
	go func() {
		resp, err := s.conn.Prompt(rpcCtx, acp.PromptRequest{
			SessionId: acp.SessionId(s.id),
			Prompt:    []acp.ContentBlock{acp.TextBlock(prompt)},
		})
		outcomeCh <- promptOutcome{resp: resp, err: err}
	}()

	var outcome promptOutcome
	select {
	case outcome = <-outcomeCh:
	case <-ctx.Done():
		// Send one explicit session/cancel without blocking Prompt return if the
		// underlying transport write is wedged.
		go func() {
			cancelCtx, cancel := context.WithTimeout(context.Background(), acpCancelTimeout)
			defer cancel()
			_ = s.conn.Cancel(cancelCtx, acp.CancelNotification{
				SessionId: acp.SessionId(s.id),
			})
		}()

		timer := time.NewTimer(acpCancelTimeout)
		select {
		case outcome = <-outcomeCh:
			timer.Stop()
		case <-timer.C:
			// Agent ignored cancel or transport is stuck: tear down transport to
			// unblock stdio/SDK goroutines and bound hangs.
			cancelRPC()
			closeCtx, cancel := context.WithTimeout(context.Background(), acpCloseEOFGrace)
			_ = s.Close(closeCtx)
			cancel()
			return ctx.Err()
		}
	}

	if outcome.err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return s.decorateError(safeACPError("acp prompt", outcome.err))
	}

	turn.emit(harness.Event{
		Type:       harness.EventResult,
		Result:     turn.finalText(),
		SessionID:  s.id,
		Usage:      mapACPUsage(outcome.resp.Usage),
		StopReason: string(outcome.resp.StopReason),
	})

	if outcome.resp.StopReason == acp.StopReasonCancelled && ctx.Err() != nil {
		return ctx.Err()
	}

	return nil
}

func (s *acpSession) decorateError(err error) error {
	if err == nil {
		return nil
	}
	diag := s.transport.StderrDiagnostic()
	if diag == "" {
		return err
	}
	return fmt.Errorf("%w (%s)", err, diag)
}
