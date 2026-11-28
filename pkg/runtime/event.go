package runtime

import (
	"cmp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/types"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/subagent"
	"github.com/docker/docker-agent/pkg/tools"
)

type Event interface {
	GetAgentName() string
}

// SessionScoped is implemented by events that belong to a specific session.
// The PersistentRuntime uses this to filter out sub-session events that
// should not be persisted into the parent session's history.
type SessionScoped interface {
	GetSessionID() string
}

// AgentContext carries optional agent attribution and timestamp for an event.
type AgentContext struct {
	AgentName string    `json:"agent_name,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

// GetAgentName returns the agent name for events embedding AgentContext.
func (a AgentContext) GetAgentName() string { return a.AgentName }

// newAgentContext creates a new AgentContext with the current timestamp.
func newAgentContext(agentName string) AgentContext {
	return AgentContext{AgentName: agentName, Timestamp: time.Now()}
}

// TurnOutcome distinguishes durable settlement from successful completion.
type TurnOutcome string

const (
	TurnCompleted TurnOutcome = "completed"
	TurnCanceled  TurnOutcome = "canceled"
	TurnFailed    TurnOutcome = "failed"
)

// BackgroundProcessesEvent replaces the authoritative background-process list for one session.
type BackgroundProcessesEvent struct {
	AgentContext

	Type      string                    `json:"type"`
	SessionID string                    `json:"session_id"`
	Processes []tools.BackgroundProcess `json:"processes"`
}

func (e *BackgroundProcessesEvent) GetSessionID() string { return e.SessionID }

// BackgroundProcessOutputEvent carries live output batches of an adopted
// background shell process. It is ephemeral: never persisted or replayed.
type BackgroundProcessOutputEvent struct {
	AgentContext

	Type       string `json:"type"`
	SessionID  string `json:"session_id"`
	ProcessID  string `json:"process_id"`
	ToolCallID string `json:"tool_call_id"`
	// Offset is the byte offset of Output within the process's full output stream.
	Offset int64  `json:"offset"`
	Output string `json:"output"`
}

func (e *BackgroundProcessOutputEvent) GetSessionID() string { return e.SessionID }

// TurnSettledEvent is published only after the accepted turn's persistence and
// child settlement succeed. StreamStopped, withdrawals and snapshots are not
// settlement signals. Identity is (SessionID, TurnID), not a stream generation.
type TurnSettledEvent struct {
	AgentContext

	Type      string      `json:"type"`
	SessionID string      `json:"session_id"`
	TurnID    string      `json:"turn_id"`
	Outcome   TurnOutcome `json:"outcome"`
	// Timing is nil when the turn was not measured (non-human, legacy, or incomplete).
	Timing *session.TurnTiming `json:"timing,omitempty"`
}

func (e *TurnSettledEvent) GetSessionID() string { return e.SessionID }

// SubagentCreatedEvent records successful canonical child admission, never a
// proposed tool call or a restored/imported tree snapshot. SessionID is the
// parent journal owner; the child incarnation is (NodeID, ChildSessionID, CreatedAt).
type SubagentCreatedEvent struct {
	AgentContext

	Type            string          `json:"type"`
	SessionID       string          `json:"session_id"`
	ParentSessionID string          `json:"parent_session_id"`
	ChildSessionID  string          `json:"child_session_id"`
	NodeID          subagent.NodeID `json:"node_id"`
	CreatedAt       time.Time       `json:"created_at"`
}

func (e *SubagentCreatedEvent) GetSessionID() string { return e.SessionID }

// PendingUserMessageAcceptedEvent is the canonical admission transition for an
// input that is durable but excluded from model context until FIFO promotion.
type PendingUserMessageAcceptedEvent struct {
	AgentContext

	InputOrigin   session.InputOrigin   `json:"input_origin,omitempty"`
	SenderID      string                `json:"sender_id,omitempty"`
	SenderName    string                `json:"sender_name,omitempty"`
	ReportOutcome session.ReportOutcome `json:"report_outcome,omitempty"`
	InputMode     string                `json:"input_mode,omitempty"`
	// Immediate is true only when durable promotion completed before publication;
	// older senders and snapshots default to false (pending).
	Immediate bool `json:"immediate,omitempty"`

	Type            string             `json:"type"`
	SessionID       string             `json:"session_id"`
	TurnID          string             `json:"turn_id"`
	Message         string             `json:"message"`
	MultiContent    []chat.MessagePart `json:"multi_content,omitempty"`
	SessionPosition int                `json:"session_position"`
}

func PendingUserMessageAccepted(sessionID, turnID, message string, multiContent []chat.MessagePart, position int) Event {
	return &PendingUserMessageAcceptedEvent{Type: "pending_user_message_accepted", SessionID: sessionID, TurnID: turnID, Message: message, MultiContent: multiContent, SessionPosition: position, AgentContext: newAgentContext("")}
}

func (e *PendingUserMessageAcceptedEvent) GetSessionID() string { return e.SessionID }

// PendingUserMessageEditedEvent replaces an accepted payload without admission or promotion.
type PendingUserMessageEditedEvent struct {
	AgentContext

	InputOrigin   session.InputOrigin   `json:"input_origin,omitempty"`
	SenderID      string                `json:"sender_id,omitempty"`
	SenderName    string                `json:"sender_name,omitempty"`
	ReportOutcome session.ReportOutcome `json:"report_outcome,omitempty"`
	InputMode     string                `json:"input_mode,omitempty"`

	Type            string             `json:"type"`
	SessionID       string             `json:"session_id"`
	TurnID          string             `json:"turn_id"`
	Message         string             `json:"message"`
	MultiContent    []chat.MessagePart `json:"multi_content,omitempty"`
	SessionPosition int                `json:"session_position"`
}

func PendingUserMessageEdited(sessionID, turnID, message string, multiContent []chat.MessagePart, position int) Event {
	return &PendingUserMessageEditedEvent{Type: "pending_user_message_edited", SessionID: sessionID, TurnID: turnID, Message: message, MultiContent: multiContent, SessionPosition: position, AgentContext: newAgentContext("")}
}

func (e *PendingUserMessageEditedEvent) GetSessionID() string { return e.SessionID }

// PendingUserMessagePromotedEvent atomically removes an admitted input from
// the pending FIFO and makes it part of the next model turn.
type PendingUserMessagePromotedEvent struct {
	AgentContext

	InputOrigin   session.InputOrigin   `json:"input_origin,omitempty"`
	SenderID      string                `json:"sender_id,omitempty"`
	SenderName    string                `json:"sender_name,omitempty"`
	ReportOutcome session.ReportOutcome `json:"report_outcome,omitempty"`
	InputMode     string                `json:"input_mode,omitempty"`

	Type            string             `json:"type"`
	SessionID       string             `json:"session_id"`
	TurnID          string             `json:"turn_id"`
	Message         string             `json:"message"`
	MultiContent    []chat.MessagePart `json:"multi_content,omitempty"`
	SessionPosition int                `json:"session_position"`
}

func PendingUserMessagePromoted(sessionID, turnID, message string, multiContent []chat.MessagePart, position int) Event {
	return &PendingUserMessagePromotedEvent{Type: "pending_user_message_promoted", SessionID: sessionID, TurnID: turnID, Message: message, MultiContent: multiContent, SessionPosition: position, AgentContext: newAgentContext("")}
}

func (e *PendingUserMessagePromotedEvent) GetSessionID() string { return e.SessionID }

// UserMessageEvent is sent when a user message is received
type UserMessageEvent struct {
	AgentContext

	// MessageID is the persisted identity of this user message ("" when the input had none).
	MessageID string `json:"message_id,omitempty"`

	ownerAppend  bool
	ownerMessage *session.Message

	InputOrigin   session.InputOrigin   `json:"input_origin,omitempty"`
	SenderID      string                `json:"sender_id,omitempty"`
	SenderName    string                `json:"sender_name,omitempty"`
	ReportOutcome session.ReportOutcome `json:"report_outcome,omitempty"`
	InputMode     string                `json:"input_mode,omitempty"`

	Type            string             `json:"type"`
	Message         string             `json:"message"`
	MultiContent    []chat.MessagePart `json:"multi_content,omitempty"`
	SessionID       string             `json:"session_id"`
	TurnID          string             `json:"turn_id,omitempty"`
	SessionPosition int                `json:"session_position"` // Index in session.Messages, -1 if unknown
}

func UserMessage(message, sessionID string, multiContent []chat.MessagePart, sessionPos ...int) Event {
	pos := -1
	if len(sessionPos) > 0 {
		pos = sessionPos[0]
	}
	return &UserMessageEvent{
		Type:            "user_message",
		Message:         message,
		MultiContent:    multiContent,
		SessionID:       sessionID,
		SessionPosition: pos,
		AgentContext:    newAgentContext(""),
	}
}

func (e *UserMessageEvent) GetSessionID() string { return e.SessionID }

// PartialToolCallEvent is sent when a tool call is first received (partial/complete)
type PartialToolCallEvent struct {
	AgentContext

	Type           string         `json:"type"`
	ToolCall       tools.ToolCall `json:"tool_call"`
	ToolDefinition *tools.Tool    `json:"tool_definition,omitempty"`
}

func PartialToolCall(toolCall tools.ToolCall, toolDefinition tools.Tool, agentName string) Event {
	var toolDef *tools.Tool
	if toolDefinition.Name != "" {
		def := toolDefinition
		toolDef = &def
	}
	return &PartialToolCallEvent{
		Type:           "partial_tool_call",
		ToolCall:       toolCall,
		ToolDefinition: toolDef,
		AgentContext:   newAgentContext(agentName),
	}
}

// ToolCallEvent is sent when a tool call is received
type ToolCallEvent struct {
	AgentContext

	Type           string         `json:"type"`
	ToolCall       tools.ToolCall `json:"tool_call"`
	ToolDefinition tools.Tool     `json:"tool_definition"`
}

func ToolCall(toolCall tools.ToolCall, toolDefinition tools.Tool, agentName string) Event {
	return &ToolCallEvent{
		Type:           "tool_call",
		ToolCall:       toolCall,
		ToolDefinition: toolDefinition,
		AgentContext:   newAgentContext(agentName),
	}
}

type ToolCallConfirmationEvent struct {
	AgentContext

	ownerPublished bool

	Type           string         `json:"type"`
	ToolCall       tools.ToolCall `json:"tool_call"`
	ToolDefinition tools.Tool     `json:"tool_definition"`
	// Metadata carries arbitrary key/value annotations attached to the
	// confirmation prompt. Toolsets contribute static metadata via
	// [tools.Tool.Metadata]; a permission_request hook can enrich it per
	// call. nil when neither source supplied any.
	Metadata  map[string]string `json:"metadata,omitempty"`
	SessionID string            `json:"session_id,omitempty"`
	RequestID string            `json:"request_id,omitempty"`
}

func (e *ToolCallConfirmationEvent) GetSessionID() string { return e.SessionID }

// SingleUseApproval reports whether this confirmation only permits a single-use
// approve/reject decision (such as an ACP harness permission request). It reads
// only the immutable ToolDefinition metadata, never hook-enriched Metadata.
func (e *ToolCallConfirmationEvent) SingleUseApproval() bool {
	return e != nil && e.ToolDefinition.Metadata["acp_approval_only"] == "true"
}

// ApprovalTitle returns a display-safe action title for confirmation prompts,
// preferring ACP title/description metadata and stripping control characters.
func (e *ToolCallConfirmationEvent) ApprovalTitle() string {
	if e == nil {
		return ""
	}
	for _, candidate := range []string{
		e.ToolDefinition.Metadata["acp_title"],
		e.ToolDefinition.Description,
		e.ToolCall.Function.Name,
	} {
		if cleaned := sanitizeApprovalTitle(candidate); cleaned != "" {
			return cleaned
		}
	}
	return "action"
}

func sanitizeApprovalTitle(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := false
	for _, r := range s {
		if unicode.IsControl(r) {
			if (r == '\n' || r == '\r' || r == '\t') && !prevSpace && b.Len() > 0 {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		if unicode.IsSpace(r) {
			if !prevSpace && b.Len() > 0 {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	return strings.TrimSpace(b.String())
}

func ToolCallConfirmation(toolCall tools.ToolCall, toolDefinition tools.Tool, agentName string, metadata map[string]string) Event {
	return &ToolCallConfirmationEvent{
		Type:           "tool_call_confirmation",
		ToolCall:       toolCall,
		ToolDefinition: toolDefinition,
		Metadata:       metadata,
		AgentContext:   newAgentContext(agentName),
	}
}

type ToolCallOutputEvent struct {
	AgentContext

	Type           string     `json:"type"`
	ToolCallID     string     `json:"tool_call_id"`
	ToolDefinition tools.Tool `json:"tool_definition"`
	Output         string     `json:"output"`
}

func ToolCallOutput(toolCallID string, toolDefinition tools.Tool, output, agentName string) Event {
	return &ToolCallOutputEvent{
		Type:           "tool_call_output",
		Output:         output,
		ToolCallID:     toolCallID,
		ToolDefinition: toolDefinition,
		AgentContext:   newAgentContext(agentName),
	}
}

type ToolCallResponseEvent struct {
	AgentContext

	Type           string                `json:"type"`
	ToolCallID     string                `json:"tool_call_id"`
	ToolDefinition tools.Tool            `json:"tool_definition"`
	Response       string                `json:"response"`
	Result         *tools.ToolCallResult `json:"result,omitempty"`
}

func ToolCallResponse(toolCallID string, toolDefinition tools.Tool, result *tools.ToolCallResult, response, agentName string) Event {
	return &ToolCallResponseEvent{
		Type:           "tool_call_response",
		Response:       response,
		Result:         result,
		ToolCallID:     toolCallID,
		ToolDefinition: toolDefinition,
		AgentContext:   newAgentContext(agentName),
	}
}

type StreamStartedEvent struct {
	AgentContext

	Type      string `json:"type"`
	SessionID string `json:"session_id,omitempty"`
}

func StreamStarted(sessionID, agentName string) Event {
	return &StreamStartedEvent{
		Type:         "stream_started",
		SessionID:    sessionID,
		AgentContext: newAgentContext(agentName),
	}
}

func (e *StreamStartedEvent) GetSessionID() string { return e.SessionID }

type AgentChoiceEvent struct {
	AgentContext

	Type      string `json:"type"`
	Content   string `json:"content"`
	SessionID string `json:"session_id,omitempty"`
	// MessageID is the assistant message this chunk belongs to. Empty when
	// the producer did not create one; it is never synthesized.
	MessageID string `json:"message_id,omitempty"`
}

func (e *AgentChoiceEvent) GetSessionID() string { return e.SessionID }

func AgentChoice(agentName, sessionID, content string, messageID ...string) Event {
	return &AgentChoiceEvent{
		Type:         "agent_choice",
		Content:      content,
		SessionID:    sessionID,
		MessageID:    firstMessageID(messageID),
		AgentContext: newAgentContext(agentName),
	}
}

type AgentChoiceReasoningEvent struct {
	AgentContext

	Type      string `json:"type"`
	Content   string `json:"content"`
	SessionID string `json:"session_id,omitempty"`
	// MessageID is the assistant message this chunk belongs to (see AgentChoiceEvent).
	MessageID string `json:"message_id,omitempty"`
}

func (e *AgentChoiceReasoningEvent) GetSessionID() string { return e.SessionID }

func AgentChoiceReasoning(agentName, sessionID, content string, messageID ...string) Event {
	return &AgentChoiceReasoningEvent{
		Type:         "agent_choice_reasoning",
		Content:      content,
		SessionID:    sessionID,
		MessageID:    firstMessageID(messageID),
		AgentContext: newAgentContext(agentName),
	}
}

// firstMessageID returns the optional message ID argument, or "" when absent.
func firstMessageID(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

// ErrorCode constants classify errors so external consumers (boards,
// dashboards) can react programmatically without parsing free-form messages.
//
// The three overflow codes ([ErrorCodeContextExceeded],
// [ErrorCodeRequestTooLarge], [ErrorCodeMediaTooLarge]) mirror
// [modelerrors.OverflowKind] and let clients render distinct, actionable
// messages for each shape (token-count overflow, wire-level body cap,
// media-size rejection) instead of one generic "context window exceeded".
const (
	ErrorCodeModelError             = "model_error"
	ErrorCodeRateLimited            = "rate_limited"
	ErrorCodeContextExceeded        = "context_exceeded"  // OverflowKindTokens
	ErrorCodeRequestTooLarge        = "request_too_large" // OverflowKindWire
	ErrorCodeMediaTooLarge          = "media_too_large"   // OverflowKindMedia
	ErrorCodeToolFailed             = "tool_failed"
	ErrorCodeHookBlocked            = "hook_blocked"
	ErrorCodeLoopDetected           = "loop_detected"
	ErrorCodeStructuredOutputFailed = "structured_output_failed"
)

type ErrorEvent struct {
	AgentContext

	Type      string `json:"type"`
	SessionID string `json:"session_id,omitempty"`
	Error     string `json:"error"`
	Code      string `json:"code,omitempty"`
}

// GetSessionID makes ErrorEvent satisfy [SessionScoped] so the existing
// isRootEvent check in the platform runner correctly distinguishes root-session
// errors from child-session errors forwarded by runForwarding.
func (e *ErrorEvent) GetSessionID() string { return e.SessionID }

func Error(msg string) Event {
	return &ErrorEvent{
		Type:  "error",
		Error: msg,
	}
}

func ErrorWithCode(code, msg string) Event {
	return &ErrorEvent{
		Type:  "error",
		Error: msg,
		Code:  code,
	}
}

// ErrorForSession creates an error event tagged with the session ID that
// produced it. Use this inside the runtime run loop where sess.ID is
// available so that isRootEvent can distinguish root-session errors from
// child-session errors forwarded by runForwarding.
func ErrorForSession(sessionID, msg string) Event {
	return &ErrorEvent{
		Type:      "error",
		SessionID: sessionID,
		Error:     msg,
	}
}

// ErrorWithCodeForSession creates an error event with a code and session ID.
// See ErrorForSession for the session-tagging rationale.
func ErrorWithCodeForSession(sessionID, code, msg string) Event {
	return &ErrorEvent{
		Type:      "error",
		SessionID: sessionID,
		Error:     msg,
		Code:      code,
	}
}

type ShellOutputEvent struct {
	AgentContext

	Type   string `json:"type"`
	Output string `json:"output"`
}

func ShellOutput(output string) Event {
	return &ShellOutputEvent{
		Type:         "shell",
		Output:       output,
		AgentContext: newAgentContext(""),
	}
}

type WarningEvent struct {
	AgentContext

	Type      string `json:"type"`
	Message   string `json:"message"`
	SessionID string `json:"session_id,omitempty"`
}

func Warning(message, agentName string) Event {
	return &WarningEvent{
		Type:         "warning",
		Message:      message,
		AgentContext: newAgentContext(agentName),
	}
}

// WarningForSession is a [Warning] tagged with the session it concerns, so a
// sub-session's warning is not presented as the root session's own notice.
func WarningForSession(sessionID, message, agentName string) Event {
	return &WarningEvent{
		Type:         "warning",
		Message:      message,
		SessionID:    sessionID,
		AgentContext: newAgentContext(agentName),
	}
}

// GetSessionID makes WarningEvent satisfy [SessionScoped]. Untagged warnings
// report "" and are treated as root-scoped.
func (e *WarningEvent) GetSessionID() string { return e.SessionID }

// ModelFallbackEvent is emitted when the runtime switches to a fallback model
// after the previous model in the chain fails. This can happen due to:
// - Retryable errors (5xx, timeouts) after exhausting retries
// - Non-retryable errors (429, 4xx) which skip retries and move immediately to fallback
type ModelFallbackEvent struct {
	AgentContext

	Type          string `json:"type"`
	FailedModel   string `json:"failed_model"`
	FallbackModel string `json:"fallback_model"`
	Reason        string `json:"reason"`
	Attempt       int    `json:"attempt"`      // Current attempt number (1-indexed)
	MaxAttempts   int    `json:"max_attempts"` // Total attempts allowed for this model
}

// ModelFallback creates a new ModelFallbackEvent.
func ModelFallback(agentName, failedModel, fallbackModel, reason string, attempt, maxAttempts int) Event {
	return &ModelFallbackEvent{
		Type:          "model_fallback",
		FailedModel:   failedModel,
		FallbackModel: fallbackModel,
		Reason:        reason,
		Attempt:       attempt,
		MaxAttempts:   maxAttempts,
		AgentContext:  AgentContext{AgentName: agentName},
	}
}

type TokenUsageEvent struct {
	AgentContext

	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	Usage     *Usage `json:"usage"`
}

type Usage struct {
	Auxiliary     []session.AuxiliaryUsage `json:"auxiliary,omitempty"`
	InputTokens   int64                    `json:"input_tokens"`
	OutputTokens  int64                    `json:"output_tokens"`
	ContextLength int64                    `json:"context_length"`
	ContextLimit  int64                    `json:"context_limit"`
	Cost          float64                  `json:"cost"`
	// OwnCost excludes embedded descendants; nil denotes a legacy aggregate-only snapshot.
	OwnCost     *float64      `json:"own_cost,omitempty"`
	LastMessage *MessageUsage `json:"last_message,omitempty"`
	// CompactionThreshold is the fraction of the context window at which
	// auto-compaction triggers for the agent that produced this snapshot,
	// so UIs can color context gauges against it. 0 means unknown;
	// consumers should fall back to [compaction.DefaultThreshold].
	CompactionThreshold float64 `json:"compaction_threshold,omitempty"`
}

// MessageUsage contains per-message usage data to include in TokenUsageEvent.
// It embeds chat.Usage and adds Cost, Model, and FinishReason fields.
type MessageUsage struct {
	chat.Usage

	Cost         float64
	Model        string
	FinishReason chat.FinishReason `json:"finish_reason,omitempty"`
}

// NewTokenUsageEvent creates a TokenUsageEvent with the given usage data.
func NewTokenUsageEvent(sessionID, agentName string, usage *Usage) Event {
	return &TokenUsageEvent{
		Type:         "token_usage",
		SessionID:    sessionID,
		Usage:        usage,
		AgentContext: newAgentContext(agentName),
	}
}

// GetSessionID makes TokenUsageEvent satisfy [SessionScoped] so the
// observer fan-out can drop sub-session events without each observer
// re-implementing the check.
func (e *TokenUsageEvent) GetSessionID() string { return e.SessionID }

// SessionUsage builds a Usage from the session's current token counts, the
// model's context limit, and the session's cost. The reported cost is the
// session's own cost plus the cost of sub-sessions embedded at load time
// (restored or branched history), which never emit events of their own.
// Sub-sessions attached during a live run are excluded: they report their
// own cost through separate per-session events, and folding them in here
// would double count in UIs that aggregate per-session entries. The
// optional compactionThreshold is the agent's configured auto-compaction
// trigger fraction (0 or omitted when unknown), passed along verbatim for
// UI gauges.
func SessionUsage(sess *session.Session, contextLimit int64, compactionThreshold ...float64) *Usage {
	// Usage() snapshots both counters under sess.mu so a concurrent
	// SetUsage/ApplyCompaction cannot tear the pair.
	input, output := sess.Usage()
	ownCost := sess.OwnCost()
	u := &Usage{
		Auxiliary:     sess.AuxiliaryUsageSnapshot(),
		InputTokens:   input,
		OutputTokens:  output,
		ContextLength: input + output,
		ContextLimit:  contextLimit,
		Cost:          ownCost + sess.EmbeddedSubSessionCost(),
		OwnCost:       &ownCost,
	}
	if len(compactionThreshold) > 0 {
		u.CompactionThreshold = compactionThreshold[0]
	}
	return u
}

type SessionTitleEvent struct {
	AgentContext

	Status    string `json:"status,omitempty"`
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	Title     string `json:"title"`
}

func SessionTitle(sessionID, title string) Event {
	return &SessionTitleEvent{
		Type:      "session_title",
		SessionID: sessionID,
		Title:     title,
	}
}

func (e *SessionTitleEvent) GetSessionID() string { return e.SessionID }

// PlanChangedEvent fires after an agent successfully mutates a shared plan
// (write, status change, or delete) through the plan toolset. It carries
// identity and version only — no content — so a UI refreshes through its own
// plan service instead of trusting an event payload. It is deliberately not
// session-scoped: shared plans are global across sessions.
type PlanChangedEvent struct {
	AgentContext

	Type   string `json:"type"`
	Scope  string `json:"scope"`
	Name   string `json:"name"`
	Action string `json:"action"`
	// Version is the plan version after a write, or the guard version of a
	// guarded delete (0 when unguarded).
	Version int `json:"version,omitempty"`
}

func PlanChanged(scope, name, action string, version int, agentName string) Event {
	return &PlanChangedEvent{
		Type:         "plan_changed",
		Scope:        scope,
		Name:         name,
		Action:       action,
		Version:      version,
		AgentContext: newAgentContext(agentName),
	}
}

type SessionSummaryEvent struct {
	AgentContext

	Type           string      `json:"type"`
	SessionID      string      `json:"session_id"`
	Summary        string      `json:"summary"`
	FirstKeptEntry int         `json:"first_kept_entry,omitempty"`
	Cost           float64     `json:"cost,omitempty"`
	Model          string      `json:"model,omitempty"`
	Usage          *chat.Usage `json:"usage,omitempty"`

	// persisted is set when the compaction path wrote this summary directly.
	// The persistence observer uses it to avoid writing the same summary again
	// on normal observed RunStream executions. It is intentionally not serialized.
	persisted bool
}

// SessionSummary builds the event announcing an applied compaction summary.
// cost is the dollar cost of producing the summary; 0 when nothing was
// billed (hook-supplied summaries, status-only remote notifications).
// model and usage attribute that cost to the model that generated the
// summary; empty/nil when no LLM call ran.
func SessionSummary(sessionID, summary, agentName string, firstKeptEntry int, cost float64, model string, usage *chat.Usage) Event {
	return &SessionSummaryEvent{
		Type:           "session_summary",
		SessionID:      sessionID,
		Summary:        summary,
		FirstKeptEntry: firstKeptEntry,
		Cost:           cost,
		Model:          model,
		Usage:          usage,
		AgentContext:   newAgentContext(agentName),
	}
}

func (e *SessionSummaryEvent) GetSessionID() string { return e.SessionID }

// Outcome values carried by a "completed" [SessionCompactionEvent].
const (
	CompactionOutcomeApplied = "applied"
	CompactionOutcomeSkipped = "skipped"
	CompactionOutcomeFailed  = "failed"
)

type SessionCompactionEvent struct {
	AgentContext

	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	Status    string `json:"status"`
	// Outcome qualifies a "completed" status: "applied" (a summary
	// replaced part of the history), "skipped" (no-op: nothing to
	// compact or the model produced no summary), or "failed" (an error
	// was emitted). Empty on "started" events and events from older
	// servers; consumers should treat empty as "applied" for backward
	// compatibility.
	Outcome string `json:"outcome,omitempty"`
}

func SessionCompaction(sessionID, status, agentName string) Event {
	return &SessionCompactionEvent{
		Type:         "session_compaction",
		SessionID:    sessionID,
		Status:       status,
		AgentContext: newAgentContext(agentName),
	}
}

// SessionCompactionCompleted is the terminal counterpart of a "started"
// [SessionCompaction] event, carrying the outcome ("applied", "skipped"
// or "failed") so consumers can render an honest completion signal.
// A "completed" event may arrive without a preceding "started" when a
// pre-compaction hook vetoes the operation; consumers replaying the
// event stream should tolerate the unpaired terminal event.
func SessionCompactionCompleted(sessionID, outcome, agentName string) Event {
	return &SessionCompactionEvent{
		Type:         "session_compaction",
		SessionID:    sessionID,
		Status:       "completed",
		Outcome:      outcome,
		AgentContext: newAgentContext(agentName),
	}
}

func (e *SessionCompactionEvent) GetSessionID() string { return e.SessionID }

// StreamStoppedEvent reports that a RunStream loop has stopped. Reason carries
// the turnEndReason* classification (normal, error, canceled) so consumers can
// tell successful completion apart from crashes and user-initiated stops.
//
// Delivery is bounded-blocking: finalizeEventChannel waits (up to a deadline)
// for the consumer to accept it, so any consumer still draining the channel
// reliably receives it, and it is dropped only once the consumer has
// abandoned the channel entirely (#4136). Still, treat the channel close, not
// receipt of this event, as the guaranteed terminal signal — it remains the
// only delivery that can never be dropped. Do not assume session-end hooks
// have finished when this event arrives: it is emitted before they run.
type StreamStoppedEvent struct {
	AgentContext

	Type      string `json:"type"`
	SessionID string `json:"session_id,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

func StreamStopped(sessionID, agentName, reason string) Event {
	return &StreamStoppedEvent{
		Type:         "stream_stopped",
		SessionID:    sessionID,
		AgentContext: newAgentContext(agentName),
		Reason:       reason,
	}
}

func (e *StreamStoppedEvent) GetSessionID() string { return e.SessionID }

// SubagentTreeEvent carries a canonical swarm snapshot. State changes can
// occur while the root is idle, so snapshots are journaled independently of runs.
type SubagentTreeEvent struct {
	AgentContext

	Type     string            `json:"type"`
	Snapshot subagent.Snapshot `json:"snapshot"`
}

// SubagentTree builds a SubagentTreeEvent from a swarm snapshot.
func SubagentTree(snapshot subagent.Snapshot) Event {
	return &SubagentTreeEvent{
		Type:     "subagent_tree",
		Snapshot: snapshot,
	}
}

// DormancyChangedEvent reports explicit authorization of a restored view.
// Dormancy is independent of ordinary runtime pause and never persisted.
type DormancyChangedEvent struct {
	AgentContext

	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	Dormant   bool   `json:"dormant"`
	Stopped   bool   `json:"stopped,omitempty"`
}

func (e *DormancyChangedEvent) GetSessionID() string { return e.SessionID }

// PausedEvent reports that the run loop has reached an iteration
// boundary and is now blocked because /pause was toggled on. It is emitted
// once the in-flight LLM request and its tool calls have finished — i.e. the
// transition from "pausing" (still finishing a roundtrip) to "paused"
// (idle until resumed). The TUI uses it to flip its indicator from
// "Pausing…" to "Paused".
type PausedEvent struct {
	AgentContext

	Type      string `json:"type"`
	SessionID string `json:"session_id,omitempty"`
}

func Paused(sessionID, agentName string) Event {
	return &PausedEvent{
		Type:         "runtime_paused",
		SessionID:    sessionID,
		AgentContext: newAgentContext(agentName),
	}
}

func (e *PausedEvent) GetSessionID() string { return e.SessionID }

// SkillOperationEvent records one accepted asynchronous fork-skill operation
// and its terminal outcome in the canonical session journal.
type SkillOperationEvent struct {
	AgentContext

	Type        string `json:"type"`
	SessionID   string `json:"session_id"`
	OperationID string `json:"operation_id"`
	Skill       string `json:"skill"`
	Status      string `json:"status"`
	Error       string `json:"error,omitempty"`
}

func SkillOperation(sessionID, agentName, operationID, skill, status, failure string) Event {
	return &SkillOperationEvent{Type: "skill_operation", AgentContext: newAgentContext(agentName), SessionID: sessionID, OperationID: operationID, Skill: skill, Status: status, Error: failure}
}
func (e *SkillOperationEvent) GetSessionID() string { return e.SessionID }

// PauseChangedEvent records session pause arm/resume transitions. PausedEvent is
// still the boundary/idle acknowledgement used by UIs for Pausing → Paused.
type PauseChangedEvent struct {
	AgentContext

	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	Paused    bool   `json:"paused"`
}

func PauseChanged(sessionID, agentName string, paused bool) Event {
	return &PauseChangedEvent{Type: "runtime_pause_changed", SessionID: sessionID, AgentContext: newAgentContext(agentName), Paused: paused}
}

func (e *PauseChangedEvent) GetSessionID() string { return e.SessionID }

// ElicitationRequestEvent is sent when an elicitation request is received from an MCP server
type ElicitationRequestEvent struct {
	AgentContext

	ownerPublished bool

	Type                string         `json:"type"`
	Message             string         `json:"message"`
	Mode                string         `json:"mode,omitempty"`
	Schema              any            `json:"schema,omitempty"`
	URL                 string         `json:"url,omitempty"`
	ElicitationID       string         `json:"elicitation_id,omitempty"`
	ServerElicitationID string         `json:"server_elicitation_id,omitempty"`
	SessionID           string         `json:"session_id,omitempty"`
	RequestID           string         `json:"request_id,omitempty"`
	Meta                map[string]any `json:"meta,omitempty"`
}

func (e *ElicitationRequestEvent) GetSessionID() string { return e.SessionID }

func ElicitationRequest(message, mode string, schema any, url, elicitationID, serverElicitationID, sessionID string, meta map[string]any, agentName string) Event {
	return &ElicitationRequestEvent{
		Type:                "elicitation_request",
		Message:             message,
		Mode:                mode,
		Schema:              schema,
		URL:                 url,
		ElicitationID:       elicitationID,
		ServerElicitationID: serverElicitationID,
		SessionID:           sessionID,
		Meta:                meta,
		AgentContext:        newAgentContext(agentName),
	}
}

type AuthorizationEvent struct {
	AgentContext

	Type         string                  `json:"type"`
	Confirmation tools.ElicitationAction `json:"confirmation"`
}

func Authorization(confirmation tools.ElicitationAction, agentName string) Event {
	return &AuthorizationEvent{
		Type:         "authorization_event",
		Confirmation: confirmation,
		AgentContext: newAgentContext(agentName),
	}
}

type MaxIterationsReachedEvent struct {
	AgentContext

	ownerPublished bool

	Type          string `json:"type"`
	MaxIterations int    `json:"max_iterations"`
	SessionID     string `json:"session_id,omitempty"`
	RequestID     string `json:"request_id,omitempty"`
}

func (e *MaxIterationsReachedEvent) GetSessionID() string { return e.SessionID }

func MaxIterationsReachedForSession(maxIterations int, sessionID, requestID string) Event {
	return &MaxIterationsReachedEvent{
		Type:          "max_iterations_reached",
		MaxIterations: maxIterations,
		SessionID:     sessionID,
		RequestID:     requestID,
	}
}

func MaxIterationsReached(maxIterations int) Event {
	return MaxIterationsReachedForSession(maxIterations, "", "")
}

// BudgetUsageEvent reports a run's spend against its configured budget.
// It is emitted after every priced turn so a UI can track consumption
// while the run is still going, rather than only learning about the
// budget at the moment it stops the agent.
//
// Fields are absent when the corresponding limit is unset, so a consumer
// can render only the ceilings the operator actually configured.
type BudgetUsageEvent struct {
	AgentContext

	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	// Budgets carries one reading per active budget, run-wide first then
	// named budgets alphabetically, so a consumer can render them in a
	// stable order.
	Budgets []BudgetStatus `json:"budgets,omitempty"`
}

// BudgetStatus is one budget's reading: its ceilings, what has been spent
// against them, and which agents did the spending.
type BudgetStatus struct {
	// Name is "run" for the top-level `budget:`, otherwise the key under
	// `budgets:`.
	Name      string  `json:"name"`
	Cost      float64 `json:"cost"`
	MaxCost   float64 `json:"max_cost,omitempty"`
	Tokens    int64   `json:"tokens"`
	MaxTokens int64   `json:"max_tokens,omitempty"`
	// ElapsedSeconds and MaxTimeSeconds are seconds rather than a
	// duration string so consumers can compute a ratio without parsing.
	ElapsedSeconds float64 `json:"elapsed_seconds"`
	MaxTimeSeconds float64 `json:"max_time_seconds,omitempty"`
	// Unpriced reports that at least one response could not be priced, so
	// Cost understates what was really spent.
	Unpriced bool `json:"unpriced,omitempty"`
	// PerAgent attributes this budget's totals to each agent that spent
	// from it, biggest spender first. Empty until a turn completes.
	PerAgent []AgentBudgetUsage `json:"per_agent,omitempty"`
}

// AgentBudgetUsage is one agent's attributed slice of a budget.
type AgentBudgetUsage struct {
	AgentName     string  `json:"agent_name"`
	Cost          float64 `json:"cost"`
	Tokens        int64   `json:"tokens"`
	ActiveSeconds float64 `json:"active_seconds"`
}

// GetSessionID implements SessionScoped so sub-session budget events can
// be attributed to the sub-session that produced them, even though they
// count against the root run's shared budget.
func (e *BudgetUsageEvent) GetSessionID() string { return e.SessionID }

func BudgetUsage(sessionID, agentName string, snaps []namedBudgetSnapshot) Event {
	budgets := make([]BudgetStatus, 0, len(snaps))
	for _, ns := range snaps {
		s := ns.Snapshot
		var perAgent []AgentBudgetUsage
		if len(s.PerAgent) > 0 {
			perAgent = make([]AgentBudgetUsage, len(s.PerAgent))
			for i, a := range s.PerAgent {
				perAgent[i] = AgentBudgetUsage{
					AgentName:     a.AgentName,
					Cost:          a.Cost,
					Tokens:        a.Tokens,
					ActiveSeconds: a.Active.Seconds(),
				}
			}
		}
		budgets = append(budgets, BudgetStatus{
			Name:           ns.Name,
			Cost:           s.Cost,
			MaxCost:        s.MaxCost,
			Tokens:         s.Tokens,
			MaxTokens:      s.MaxTokens,
			ElapsedSeconds: s.Elapsed.Seconds(),
			MaxTimeSeconds: s.MaxTime.Seconds(),
			Unpriced:       s.Unpriced,
			PerAgent:       perAgent,
		})
	}
	return &BudgetUsageEvent{
		Type:         "budget_usage",
		SessionID:    sessionID,
		AgentContext: newAgentContext(agentName),
		Budgets:      budgets,
	}
}

// BudgetExceededEvent is emitted once, when a run crosses a configured
// budget ceiling and is stopped. Limit names the YAML key that tripped
// ("max_cost", "max_tokens", "max_time") so an operator knows which one
// to raise.
type BudgetExceededEvent struct {
	AgentContext

	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	// Budget names which budget tripped: "run" for the top-level
	// `budget:`, otherwise the key under `budgets:`.
	Budget string `json:"budget"`
	Limit  string `json:"limit"`
	Used   string `json:"used"`
	Max    string `json:"max"`
	// ConfigPath is the YAML path of the limit that tripped, e.g.
	// "budgets.tight.max_cost", so an operator knows exactly what to edit.
	ConfigPath string `json:"config_path"`
	Message    string `json:"message"`
	// StopMessage is the assistant stop message the runtime appends to the
	// session right after this event. message_added events carry no JSON
	// payload, so this is how JSON consumers (the evaluation pipeline
	// reading `run --exec --json` output) see the message a budget stop
	// records. Its dedicated type carries only agent name, role, content,
	// and creation time; tool calls, reasoning, model, usage, and cost
	// cannot be represented at all.
	StopMessage *BudgetStopMessage `json:"stop_message,omitempty"`
}

// BudgetStopMessage is the wire form of the stop message embedded in a
// BudgetExceededEvent. It mirrors the JSON shape of [session.Message]
// ({"agent_name":...,"message":{...}}) restricted to the safe fields, so
// no caller can ever put reasoning, tool calls, model, usage, or cost on
// the wire.
type BudgetStopMessage struct {
	AgentName string                `json:"agent_name,omitempty"`
	Message   BudgetStopChatMessage `json:"message"`
}

// BudgetStopChatMessage is the inner chat message of a BudgetStopMessage,
// mirroring [chat.Message]'s JSON keys for the allowed fields only.
type BudgetStopChatMessage struct {
	Role      chat.MessageRole `json:"role"`
	Content   string           `json:"content"`
	CreatedAt string           `json:"created_at,omitempty"`
}

func (e *BudgetExceededEvent) GetSessionID() string { return e.SessionID }

// BudgetExceeded builds the budget_exceeded event. Only the safe fields of
// stopMessage (role, content, creation time) are copied onto the wire, so
// a caller cannot leak the other chat.Message fields. A nil stopMessage
// omits stop_message entirely.
func BudgetExceeded(sessionID, agentName string, br budgetBreach, stopMessage *chat.Message) Event {
	var stop *BudgetStopMessage
	if stopMessage != nil {
		stop = &BudgetStopMessage{
			AgentName: agentName,
			Message: BudgetStopChatMessage{
				Role:      stopMessage.Role,
				Content:   stopMessage.Content,
				CreatedAt: stopMessage.CreatedAt,
			},
		}
	}
	return &BudgetExceededEvent{
		Type:         "budget_exceeded",
		SessionID:    sessionID,
		AgentContext: newAgentContext(agentName),
		Budget:       br.Budget,
		Limit:        string(br.Limit),
		Used:         br.Used,
		Max:          br.Max,
		ConfigPath:   br.configPath(),
		Message:      br.Message(),
		StopMessage:  stop,
	}
}

// MCPInitStartedEvent is for MCP initialization lifecycle events
type MCPInitStartedEvent struct {
	AgentContext

	Type string `json:"type"`
}

func MCPInitStarted(agentName string) Event {
	return &MCPInitStartedEvent{
		Type:         "mcp_init_started",
		AgentContext: newAgentContext(agentName),
	}
}

type MCPInitFinishedEvent struct {
	AgentContext

	Type string `json:"type"`
}

func MCPInitFinished(agentName string) Event {
	return &MCPInitFinishedEvent{
		Type:         "mcp_init_finished",
		AgentContext: newAgentContext(agentName),
	}
}

// AgentInfoEvent is sent when agent information is available or changes
type AgentInfoEvent struct {
	AgentContext

	Type           string `json:"type"`
	AgentName      string `json:"agent_name"`
	Model          string `json:"model"` // this is in provider/model format (e.g., "openai/gpt-4o")
	Description    string `json:"description"`
	WelcomeMessage string `json:"welcome_message,omitempty"`
	ContextLimit   int64  `json:"context_limit,omitempty"`
	// CompactionModel is the identity ("provider/model") of the agent's
	// dedicated compaction model, set only when it actually caps ContextLimit
	// below the primary model's own window.
	CompactionModel string `json:"compaction_model,omitempty"`
	// PrimaryContextLimit is the primary model's own context window, set
	// only alongside CompactionModel.
	PrimaryContextLimit int64 `json:"primary_context_limit,omitempty"`
	// Nil means unknown; model-only update events may omit this field.
	ExecutionCapabilities *ExecutionCapabilities `json:"execution_capabilities,omitempty"`
}

func AgentInfo(agentName, model, description, welcomeMessage string, contextLimit ...int64) Event {
	var limit int64
	if len(contextLimit) > 0 {
		limit = contextLimit[0]
	}
	return &AgentInfoEvent{
		Type:           "agent_info",
		AgentName:      agentName,
		Model:          model,
		Description:    description,
		WelcomeMessage: welcomeMessage,
		ContextLimit:   limit,
		AgentContext:   newAgentContext(agentName),
	}
}

// ThinkingDetails describes the primary binding targeted by reasoning controls.
// It is separate from the active model, which may be a cooldown fallback.
type ThinkingDetails struct {
	ModelRef string   `json:"model_ref,omitempty"`
	Mode     string   `json:"mode,omitempty"`
	Level    string   `json:"level,omitempty"`
	Levels   []string `json:"levels,omitempty"`
	CanCycle bool     `json:"can_cycle,omitempty"`
}

// AgentDetails contains information about an agent for display in the sidebar
type AgentDetails struct {
	Harness         string                     `json:"harness,omitempty"`
	SubagentTargets []subagent.AllowedSubagent `json:"subagent_targets,omitempty"`
	Name            string                     `json:"name"`
	Description     string                     `json:"description"`
	Provider        string                     `json:"provider"`
	Model           string                     `json:"model"`
	// ModelID is canonical provider model identity; ModelName is its display label.
	ModelID   string `json:"model_id,omitempty"`
	ModelName string `json:"model_name,omitempty"`
	// ThinkingMode distinguishes default/off/adaptive/effort/tokens/unknown/unsupported.
	// ThinkingLevel retains the actual effort tier or decimal token budget.
	ThinkingMode     string   `json:"thinking_mode,omitempty"`
	ThinkingLevel    string   `json:"thinking_level,omitempty"`
	ThinkingLevels   []string `json:"thinking_levels,omitempty"`
	CanCycleThinking bool     `json:"can_cycle_thinking,omitempty"`
	// PrimaryThinking is present during fallback, even when primary reasoning
	// is unsupported. Active-model Thinking fields never describe this target.
	PrimaryThinking *ThinkingDetails `json:"primary_thinking,omitempty"`
	// Thinking is a short label describing the model's current thinking-effort
	// configuration: an effort level (e.g. "high"), "adaptive", a decimal token
	// count for token-based budgets, or "off" when disabled. Empty when the
	// model has no selectable thinking configuration.
	Thinking              string                 `json:"thinking,omitempty"`
	Commands              types.Commands         `json:"commands,omitempty"`
	ExecutionCapabilities *ExecutionCapabilities `json:"execution_capabilities,omitempty"`
}

// TeamInfoEvent is sent when team information is available
type TeamInfoEvent struct {
	AgentContext

	Type            string         `json:"type"`
	AvailableAgents []AgentDetails `json:"available_agents"`
	CurrentAgent    string         `json:"current_agent"`
}

func TeamInfo(availableAgents []AgentDetails, currentAgent string) Event {
	return &TeamInfoEvent{
		Type:            "team_info",
		AvailableAgents: availableAgents,
		CurrentAgent:    currentAgent,
		AgentContext:    newAgentContext(currentAgent),
	}
}

// AgentSwitchingEvent is sent when agent switching starts or stops
type AgentSwitchingEvent struct {
	AgentContext

	Type      string `json:"type"`
	Switching bool   `json:"switching"`
	FromAgent string `json:"from_agent,omitempty"`
	ToAgent   string `json:"to_agent,omitempty"`
}

func AgentSwitching(switching bool, fromAgent, toAgent string) Event {
	return &AgentSwitchingEvent{
		Type:         "agent_switching",
		Switching:    switching,
		FromAgent:    fromAgent,
		ToAgent:      toAgent,
		AgentContext: newAgentContext(cmp.Or(toAgent, fromAgent)),
	}
}

// ToolsetInfoEvent is sent when toolset information is available
// When Loading is true, more tools may still be loading (e.g., MCP servers starting)
type ToolsetInfoEvent struct {
	AgentContext

	Type           string `json:"type"`
	AvailableTools int    `json:"available_tools"`
	Loading        bool   `json:"loading"`
}

func ToolsetInfo(availableTools int, loading bool, agentName string) Event {
	return &ToolsetInfoEvent{
		Type:           "toolset_info",
		AvailableTools: availableTools,
		Loading:        loading,
		AgentContext:   newAgentContext(agentName),
	}
}

// RAGIndexingStartedEvent is for RAG lifecycle events
type RAGIndexingStartedEvent struct {
	AgentContext

	Type         string `json:"type"`
	RAGName      string `json:"rag_name"`
	StrategyName string `json:"strategy_name"`
}

func RAGIndexingStarted(ragName, strategyName string) Event {
	return &RAGIndexingStartedEvent{
		Type:         "rag_indexing_started",
		RAGName:      ragName,
		StrategyName: strategyName,
		AgentContext: newAgentContext(""),
	}
}

type RAGIndexingProgressEvent struct {
	AgentContext

	Type         string `json:"type"`
	RAGName      string `json:"rag_name"`
	StrategyName string `json:"strategy_name"`
	Current      int    `json:"current"`
	Total        int    `json:"total"`
}

func RAGIndexingProgress(ragName, strategyName string, current, total int, agentName string) Event {
	return &RAGIndexingProgressEvent{
		Type:         "rag_indexing_progress",
		RAGName:      ragName,
		StrategyName: strategyName,
		Current:      current,
		Total:        total,
		AgentContext: newAgentContext(agentName),
	}
}

type RAGIndexingCompletedEvent struct {
	AgentContext

	Type         string `json:"type"`
	RAGName      string `json:"rag_name"`
	StrategyName string `json:"strategy_name"`
}

func RAGIndexingCompleted(ragName, strategyName string) Event {
	return &RAGIndexingCompletedEvent{
		Type:         "rag_indexing_completed",
		RAGName:      ragName,
		StrategyName: strategyName,
		AgentContext: newAgentContext(""),
	}
}

// HookStartedEvent is emitted when a configured hook event begins dispatching.
type HookStartedEvent struct {
	AgentContext

	Type      string          `json:"type"`
	SessionID string          `json:"session_id"`
	HookEvent hooks.EventType `json:"hook_event"`
}

func (e *HookStartedEvent) GetSessionID() string { return e.SessionID }

func HookStarted(event hooks.EventType, sessionID, agentName string) Event {
	return &HookStartedEvent{
		Type:         "hook_started",
		SessionID:    sessionID,
		HookEvent:    event,
		AgentContext: newAgentContext(agentName),
	}
}

// HookFinishedEvent is emitted when a configured hook event completes.
type HookFinishedEvent struct {
	AgentContext

	Type       string          `json:"type"`
	SessionID  string          `json:"session_id"`
	HookEvent  hooks.EventType `json:"hook_event"`
	DurationMs int64           `json:"duration_ms"`
	Allowed    bool            `json:"allowed"`
	Error      string          `json:"error,omitempty"`
	Message    string          `json:"message,omitempty"`
}

func (e *HookFinishedEvent) GetSessionID() string { return e.SessionID }

func HookFinished(event hooks.EventType, sessionID string, result *hooks.Result, dispatchErr error, duration time.Duration, agentName string) Event {
	e := &HookFinishedEvent{
		Type:         "hook_finished",
		SessionID:    sessionID,
		HookEvent:    event,
		DurationMs:   duration.Milliseconds(),
		Allowed:      true,
		AgentContext: newAgentContext(agentName),
	}
	if result != nil {
		e.Allowed = result.Allowed
		e.Message = result.Message
	}
	if dispatchErr != nil {
		e.Allowed = false
		e.Error = dispatchErr.Error()
	}
	return e
}

// HookBlockedEvent is sent when a pre-tool hook blocks a tool call
type HookBlockedEvent struct {
	AgentContext

	Type           string         `json:"type"`
	ToolCall       tools.ToolCall `json:"tool_call"`
	ToolDefinition tools.Tool     `json:"tool_definition"`
	Message        string         `json:"message"`
}

func HookBlocked(toolCall tools.ToolCall, toolDefinition tools.Tool, message, agentName string) Event {
	return &HookBlockedEvent{
		Type:           "hook_blocked",
		ToolCall:       toolCall,
		ToolDefinition: toolDefinition,
		Message:        message,
		AgentContext:   newAgentContext(agentName),
	}
}

// MessageAddedEvent is emitted when a message is added to the session.
// This event is used by the PersistentRuntime wrapper to persist messages.
type MessageAddedEvent struct {
	AgentContext

	Type           string             `json:"type"`
	SessionID      string             `json:"session_id"`
	Message        *session.Message   `json:"-"`
	GeneratedMedia []chat.MessagePart `json:"generated_media,omitempty"`
	boundaryOnly   bool
	ownerMessage   *session.Message
	// SessionPosition is the index in session.Messages the message was
	// committed at, -1 when unknown. Emission happens synchronously after
	// the commit and the event stream preserves order, so viewers merging a
	// transcript snapshot with the live stream use it as an exact
	// reconciliation anchor (see the attach protocol notes).
	SessionPosition int              `json:"session_position"`
	MessageRole     chat.MessageRole `json:"message_role,omitempty"`
	ToolCallIDs     []string         `json:"tool_call_ids,omitempty"`
}

func (e *MessageAddedEvent) GetSessionID() string { return e.SessionID }

func MessageAdded(sessionID string, msg *session.Message, agentName string) Event {
	return MessageAddedAt(sessionID, msg, agentName, -1)
}

// MessageAddedAt is MessageAdded with the commit position stamp.
func MessageAddedAt(sessionID string, msg *session.Message, agentName string, position int) Event {
	event := &MessageAddedEvent{
		Type: "message_added", SessionID: sessionID, Message: msg,
		SessionPosition: position, AgentContext: newAgentContext(agentName),
	}
	if msg != nil {
		event.GeneratedMedia = generatedMediaParts(msg)
		event.MessageRole = msg.Message.Role
		event.ToolCallIDs = event.CommittedToolCallIDs()
	}
	return event
}

func (e *MessageAddedEvent) CommittedRole() chat.MessageRole {
	if e.Message != nil {
		return e.Message.Message.Role
	}
	return e.MessageRole
}

func (e *MessageAddedEvent) CommittedToolCallIDs() []string {
	if e.Message == nil {
		return e.ToolCallIDs
	}
	ids := make([]string, 0, len(e.Message.Message.ToolCalls))
	for _, call := range e.Message.Message.ToolCalls {
		if call.ID != "" && !slices.Contains(ids, call.ID) {
			ids = append(ids, call.ID)
		}
	}
	for _, part := range e.Message.Message.Presentation {
		if part.Type == chat.AssistantPartToolCall && part.ToolCallID != "" && !slices.Contains(ids, part.ToolCallID) {
			ids = append(ids, part.ToolCallID)
		}
	}
	// omitempty drops an empty list on the wire; keep nil so a snapshot decoded
	// from JSON compares equal to the original event.
	if len(ids) == 0 {
		return nil
	}
	return ids
}

// SubSessionCompletedEvent is emitted when a sub-session completes and is added to parent.
// This event is used by the PersistentRuntime wrapper to persist sub-sessions.
type SubSessionCompletedEvent struct {
	AgentContext

	Type            string `json:"type"`
	ParentSessionID string `json:"parent_session_id"`
	SubSession      any    `json:"sub_session"` // *session.Session
}

func SubSessionCompleted(parentSessionID string, subSession any, agentName string) Event {
	return &SubSessionCompletedEvent{
		Type:            "sub_session_completed",
		ParentSessionID: parentSessionID,
		SubSession:      subSession,
		AgentContext:    newAgentContext(agentName),
	}
}
