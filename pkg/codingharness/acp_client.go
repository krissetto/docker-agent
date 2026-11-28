package codingharness

import (
	"context"
	"sync"

	acp "github.com/coder/acp-go-sdk"

	"github.com/docker/docker-agent/pkg/harness"
)

// acpClient implements acp.Client. It deliberately refuses all client FS and
// terminal RPCs and routes session updates & permission requests to the active turn.
type acpClient struct {
	mu         sync.RWMutex
	activeTurn *acpTurn
}

var _ acp.Client = (*acpClient)(nil)

func (c *acpClient) setTurn(turn *acpTurn) {
	c.mu.Lock()
	c.activeTurn = turn
	c.mu.Unlock()
}

func (c *acpClient) clearTurn() {
	c.mu.Lock()
	c.activeTurn = nil
	c.mu.Unlock()
}

func (c *acpClient) clearTurnIf(turn *acpTurn) {
	c.mu.Lock()
	if c.activeTurn == turn {
		c.activeTurn = nil
	}
	c.mu.Unlock()
}

func (c *acpClient) currentTurn() *acpTurn {
	c.mu.RLock()
	turn := c.activeTurn
	c.mu.RUnlock()
	return turn
}

func (c *acpClient) SessionUpdate(_ context.Context, params acp.SessionNotification) error {
	turn := c.currentTurn()
	if turn == nil || string(params.SessionId) != turn.sessionID {
		return nil
	}
	turn.handleSessionUpdate(params.Update)
	return nil
}

func (c *acpClient) RequestPermission(ctx context.Context, params acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	turn := c.currentTurn()
	if turn == nil || string(params.SessionId) != turn.sessionID || turn.ctx.Err() != nil || ctx.Err() != nil {
		return acp.RequestPermissionResponse{
			Outcome: acp.NewRequestPermissionOutcomeCancelled(),
		}, nil
	}

	if turn.host.RequestPermission == nil {
		return acp.RequestPermissionResponse{
			Outcome: mapPermissionDecision(harness.RejectOnce, params.Options),
		}, nil
	}

	// Bind permission request lifetime to both the RPC context and the active turn context.
	permCtx, cancel := context.WithCancel(turn.ctx)
	defer cancel()
	go func() {
		select {
		case <-ctx.Done():
			cancel()
		case <-permCtx.Done():
		}
	}()

	// Permission requests may carry only a toolCallId and a patch to its last
	// reported state. Never substitute another call's details.
	turn.eventMu.Lock()
	req := harness.PermissionRequest{ToolID: string(params.ToolCall.ToolCallId)}
	if known := turn.toolCalls[params.ToolCall.ToolCallId]; known != nil {
		req.Title, req.Kind, req.Arguments = known.name, known.kind, known.args
	}
	turn.eventMu.Unlock()
	if params.ToolCall.RawInput != nil {
		req.Arguments = marshalRawJSON(params.ToolCall.RawInput)
	}
	if params.ToolCall.Title != nil {
		req.Title = *params.ToolCall.Title
	}
	if params.ToolCall.Kind != nil {
		req.Kind = string(*params.ToolCall.Kind)
	}

	decision, err := turn.host.RequestPermission(permCtx, req)
	if err != nil || permCtx.Err() != nil {
		return acp.RequestPermissionResponse{
			Outcome: acp.NewRequestPermissionOutcomeCancelled(),
		}, nil
	}

	return acp.RequestPermissionResponse{
		Outcome: mapPermissionDecision(decision, params.Options),
	}, nil
}

// mapPermissionDecision maps a harness.PermissionDecision onto the options
// offered by the ACP agent by PermissionOptionKind. It never upgrades a
// single-use decision into a permanent grant (allow_always).
func mapPermissionDecision(decision harness.PermissionDecision, options []acp.PermissionOption) acp.RequestPermissionOutcome {
	var wantKind acp.PermissionOptionKind
	switch decision {
	case harness.AllowOnce:
		wantKind = acp.PermissionOptionKindAllowOnce
	case harness.RejectOnce:
		wantKind = acp.PermissionOptionKindRejectOnce
	case harness.Cancelled:
		return acp.NewRequestPermissionOutcomeCancelled()
	default:
		return acp.NewRequestPermissionOutcomeCancelled()
	}

	seen := make(map[acp.PermissionOptionId]bool, len(options))
	var id acp.PermissionOptionId
	for _, opt := range options {
		if opt.OptionId == "" || seen[opt.OptionId] {
			return acp.NewRequestPermissionOutcomeCancelled()
		}
		seen[opt.OptionId] = true
		if id == "" && opt.Kind == wantKind {
			id = opt.OptionId
		}
	}
	if id != "" {
		return acp.NewRequestPermissionOutcomeSelected(id)
	}
	return acp.NewRequestPermissionOutcomeCancelled()
}

func (c *acpClient) ReadTextFile(_ context.Context, _ acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	return acp.ReadTextFileResponse{}, acp.NewMethodNotFound("fs/read_text_file")
}

func (c *acpClient) WriteTextFile(_ context.Context, _ acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	return acp.WriteTextFileResponse{}, acp.NewMethodNotFound("fs/write_text_file")
}

func (c *acpClient) CreateTerminal(_ context.Context, _ acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	return acp.CreateTerminalResponse{}, acp.NewMethodNotFound("terminal/create")
}

func (c *acpClient) KillTerminal(_ context.Context, _ acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	return acp.KillTerminalResponse{}, acp.NewMethodNotFound("terminal/kill")
}

func (c *acpClient) TerminalOutput(_ context.Context, _ acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	return acp.TerminalOutputResponse{}, acp.NewMethodNotFound("terminal/output")
}

func (c *acpClient) ReleaseTerminal(_ context.Context, _ acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	return acp.ReleaseTerminalResponse{}, acp.NewMethodNotFound("terminal/release")
}

func (c *acpClient) WaitForTerminalExit(_ context.Context, _ acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	return acp.WaitForTerminalExitResponse{}, acp.NewMethodNotFound("terminal/wait_for_exit")
}
