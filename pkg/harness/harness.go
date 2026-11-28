// Package harness defines the contract between the runtime and external
// coding harnesses (Claude Code, Codex, ...) that agents configured with
// `harness:` delegate to. It carries no driver: pkg/codingharness implements
// it, and the runtime only links a driver once one is registered with
// runtime.RegisterHarness.
package harness

import (
	"context"

	"github.com/docker/docker-agent/pkg/config/latest"
)

// EventType identifies an Event.
type EventType string

const (
	EventText          EventType = "text"
	EventResult        EventType = "result"
	EventToolCallStart EventType = "tool_call_start"
	EventToolCallDelta EventType = "tool_call_delta"
	EventToolCall      EventType = "tool_call"
	EventToolResult    EventType = "tool_result"
	EventReasoning     EventType = "reasoning"
	EventSessionID     EventType = "session_id"
)

// Event is one streamed event from an external coding harness.
type Event struct {
	Type                     EventType
	Text                     string
	Result                   string
	SessionID                string
	Usage                    *Usage
	ToolID                   string
	ToolName                 string
	ToolArgs                 string
	ToolOutput               string
	ToolError                bool
	Reasoning                string
	Plan                     []PlanEntry
	ContextUsed, ContextSize int
	SessionCost              *float64 // Cumulative cost in USD; never a per-turn charge.
	StopReason               string   // For session drivers, reported on EventResult.
}

// Usage is the token and cost report a harness emits with its result.
type Usage struct {
	InputTokens              int
	OutputTokens             int
	CacheReadInputTokens     int
	CacheCreationInputTokens int
	TotalCostUSD             float64
}

// Provider drives one external coding harness for an agent.
type Provider interface {
	Name() string
	Run(ctx context.Context, prompt string, handle func(Event)) error
	Resume(ctx context.Context, sessionID, prompt string, handle func(Event)) error
}

// Factory builds the Provider for a harness configuration.
type Factory func(cfg *latest.HarnessConfig) (Provider, error)

// SessionOpener is implemented by drivers that can keep a transport across turns.
// Open's context bounds the handshake, not the returned session's lifetime.
type SessionOpener interface {
	Open(context.Context, OpenRequest) (Session, error)
}

type OpenRequest struct {
	WorkingDir string
	// ExternalID, when set, must be resumed; silently starting over loses history.
	ExternalID string
}

type Session interface {
	ID() string
	Done() <-chan struct{}
	Prompt(context.Context, string, TurnHost) error
	Close(context.Context) error
}

// TurnHost callbacks expire when Prompt returns. Event calls are serialized;
// permission requests may run concurrently and must be bound to this turn.
type TurnHost struct {
	Event             func(Event)
	RequestPermission func(context.Context, PermissionRequest) (PermissionDecision, error)
}

type PermissionRequest struct {
	ToolID, Title, Kind, Arguments string
}

type PermissionDecision string

const (
	AllowOnce  PermissionDecision = "allow_once"
	RejectOnce PermissionDecision = "reject_once"
	Cancelled  PermissionDecision = "cancelled"
)

const (
	EventToolOutput   EventType = "tool_output"
	EventPlan         EventType = "plan"
	EventContextUsage EventType = "context_usage"
)

type PlanEntry struct{ Content, Status, Priority string }
