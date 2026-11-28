package runtime

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/harness"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

type interactiveRouteState struct {
	refs         int
	disconnected chan struct{}
}

type interactiveRouteTracker struct {
	mu     sync.Mutex
	routes map[string]*interactiveRouteState
}

func (r *LocalRuntime) acquireInteractiveRoute(rootSessionID string) func() {
	if r == nil || rootSessionID == "" {
		return func() {}
	}
	t := &r.interactiveRoutes
	t.mu.Lock()
	if t.routes == nil {
		t.routes = make(map[string]*interactiveRouteState)
	}
	state := t.routes[rootSessionID]
	if state == nil {
		state = &interactiveRouteState{disconnected: make(chan struct{})}
		t.routes[rootSessionID] = state
	}
	state.refs++
	t.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			current := t.routes[rootSessionID]
			if current == nil {
				return
			}
			current.refs--
			if current.refs <= 0 {
				close(current.disconnected)
				delete(t.routes, rootSessionID)
			}
		})
	}
}

func (r *LocalRuntime) withInteractiveRouteContext(ctx context.Context, rootSessionID string) (context.Context, context.CancelFunc, bool) {
	if r == nil || rootSessionID == "" {
		return ctx, func() {}, false
	}
	t := &r.interactiveRoutes
	t.mu.Lock()
	state := t.routes[rootSessionID]
	var disconnected <-chan struct{}
	if state != nil && state.refs > 0 {
		disconnected = state.disconnected
	}
	t.mu.Unlock()
	if disconnected == nil {
		return ctx, func() {}, false
	}
	routeCtx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-disconnected:
			cancel(ErrSessionClosed)
		case <-routeCtx.Done():
		}
	}()
	return routeCtx, func() {
		cancel(nil)
		<-done
	}, true
}

func (r *LocalRuntime) rootSessionIDFor(sess *session.Session) string {
	if sess == nil {
		return ""
	}
	if r != nil && r.subagents != nil {
		if root := r.subagents.rootSessionLockedSafe(sess.ID); root != "" {
			return root
		}
	}
	if sess.ParentID != "" {
		return sess.ParentID
	}
	return sess.ID
}

// acpHarnessToolName maps an ACP permission request into a collision-resistant
// namespace (`acp.<preset-or-custom>.<normalized kind>`) so external titles or
// kinds can never masquerade as native tools like `read_file` or `shell`.
func acpHarnessToolName(a *agent.Agent, kind string) string {
	preset := "custom"
	if a != nil && a.Harness() != nil {
		if raw := strings.TrimSpace(a.Harness().Preset); raw != "" {
			preset = normalizeACPSegment(raw, "custom")
		}
	}
	normalizedKind := normalizeACPSegment(strings.TrimSpace(kind), "unknown")
	return "acp." + preset + "." + normalizedKind
}

func normalizeACPSegment(raw, fallback string) string {
	if raw == "" {
		return fallback
	}
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "_%02x", raw[i])
	}
	if b.Len() == 0 {
		return fallback
	}
	return b.String()
}

// freshPolicySession returns a session snapshot carrying the latest policy,
// permissions, and interactivity state from the canonical driver when active,
// so mid-turn policy changes take effect immediately.
func (r *LocalRuntime) freshPolicySession(ctx context.Context, sess *session.Session) (*session.Session, error) {
	gateSess := sess.Clone()
	if r.sessionDrivers != nil {
		if d, ok := r.sessionDrivers.Lookup(sess.ID); ok {
			err := d.ownerCall(ctx, func() error {
				if d.stopped || d.sess == nil {
					return ErrSessionClosed
				}
				approved, policy, perms := d.sess.SafetySettings()
				if policy == "" && approved {
					policy = session.SafetyPolicyAutonomous
				}
				gateSess.SetSafetyPolicy(policy)
				gateSess.Permissions = perms
				gateSess.NonInteractive = d.sess.NonInteractive
				return nil
			})
			if err != nil {
				return nil, err
			}
		}
	}
	if r.nonInteractive || isNonInteractiveSession(ctx) || !tools.InteractivePromptsAllowed(ctx) {
		gateSess.NonInteractive = true
	}
	return gateSess, nil
}

type trackedConfirmationEmitter struct {
	*sinkEmitter
	requestID string
	resumeCh  <-chan ResumeRequest
}

func (e *trackedConfirmationEmitter) RegisterToolCallConfirmation(ctx context.Context, requestID string, toolCall tools.ToolCall, tool tools.Tool, agentName string, metadata map[string]string) (<-chan ResumeRequest, error) {
	ch, err := e.sinkEmitter.RegisterToolCallConfirmation(ctx, requestID, toolCall, tool, agentName, metadata)
	if err == nil {
		e.requestID = requestID
		e.resumeCh = ch
	}
	return ch, err
}

// harnessPermission gates an external coding harness's tool permission request
// through the runtime's safety, hook, permission-checker, and interactive
// confirmation pipeline without executing the tool or persisting lasting grants.
func (r *LocalRuntime) harnessPermission(
	ctx context.Context,
	sess *session.Session,
	a *agent.Agent,
	events EventSink,
	req harness.PermissionRequest,
) (harness.PermissionDecision, error) {
	if err := ctx.Err(); err != nil {
		return harness.Cancelled, err
	}
	if r == nil || sess == nil || a == nil {
		return harness.RejectOnce, ErrSessionClosed
	}

	rootID := r.rootSessionIDFor(sess)
	gateCtx, cancelRoute, interactiveRoot := r.withInteractiveRouteContext(ctx, rootID)
	defer cancelRoute()

	gateSess, err := r.freshPolicySession(gateCtx, sess)
	if err != nil {
		if gateCtx.Err() != nil {
			return harness.Cancelled, gateCtx.Err()
		}
		return harness.RejectOnce, err
	}

	// Async children intentionally suppress their own prompts. Only an active,
	// answering view of the real parent tree can take responsibility instead.
	if interactiveRoot && !r.nonInteractive && gateSess.AsyncSubagent && gateSess.ParentID != "" && rootID != gateSess.ID {
		gateSess.NonInteractive = false
	}

	if events == nil {
		events = EventSinkFunc(func(Event) {})
	}

	toolName := acpHarnessToolName(a, req.Kind)
	toolID := strings.TrimSpace(req.ToolID)
	if toolID == "" {
		toolID = "harness_" + uuid.NewString()
	}
	args := harnessToolCallArguments(harness.Event{ToolArgs: req.Arguments})
	if args == "" {
		args = "{}"
	}
	tc := tools.ToolCall{
		ID:   toolID,
		Type: "function",
		Function: tools.FunctionCall{
			Name:      toolName,
			Arguments: args,
		},
	}
	meta := map[string]string{
		"acp_approval_only": "true",
		"acp_tool_id":       toolID,
	}
	if title := strings.TrimSpace(req.Title); title != "" {
		meta["acp_title"] = title
	}
	if kind := strings.TrimSpace(req.Kind); kind != "" {
		meta["acp_kind"] = kind
	}
	tool := tools.Tool{
		Name:        toolName,
		Category:    "harness",
		Description: strings.TrimSpace(req.Title),
		Metadata:    meta,
	}

	em := &trackedConfirmationEmitter{
		sinkEmitter: &sinkEmitter{runtime: r, events: events, sessionID: sess.ID},
	}
	gate := &toolexec.Gate{
		Sess:                    gateSess,
		Agent:                   a,
		Emitter:                 em,
		RequireResponseIdentity: true,
		Hooks:                   &hookDispatcher{r: r, events: events},
		Permissions:             func(s *session.Session) []toolexec.NamedChecker { return r.permissionCheckersForContext(gateCtx, s) },
	}

	outcome, err := gate.AuthorizeCall(gateCtx, tc, tool)
	switch outcome {
	case toolexec.ApprovalAllowOnce:
		return harness.AllowOnce, nil
	case toolexec.ApprovalCanceled:
		if em.requestID != "" && em.resumeCh != nil && r.sessionDrivers != nil {
			if d, ok := r.sessionDrivers.Lookup(sess.ID); ok {
				d.abandonConfirmation(ctx, em.requestID, em.resumeCh)
			}
		}
		return harness.Cancelled, err
	default:
		return harness.RejectOnce, err
	}
}
