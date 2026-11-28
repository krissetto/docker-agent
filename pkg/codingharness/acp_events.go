package codingharness

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	acp "github.com/coder/acp-go-sdk"

	"github.com/docker/docker-agent/pkg/harness"
)

// acpTurn holds the state for a single in-flight Prompt call.
type acpTurn struct {
	ctx       context.Context
	sessionID string
	host      harness.TurnHost

	eventMu    sync.Mutex
	expired    bool
	resultText strings.Builder
	toolCalls  map[acp.ToolCallId]*trackedToolCall
}

type trackedToolCall struct {
	kind string
	name string
	args string
}

func newACPTurn(ctx context.Context, sessionID string, host harness.TurnHost) *acpTurn {
	return &acpTurn{
		ctx:       ctx,
		sessionID: sessionID,
		host:      host,
		toolCalls: make(map[acp.ToolCallId]*trackedToolCall),
	}
}

func (t *acpTurn) expire() {
	t.eventMu.Lock()
	t.expired = true
	t.eventMu.Unlock()
}

func (t *acpTurn) emit(ev harness.Event) {
	t.eventMu.Lock()
	defer t.eventMu.Unlock()
	if t.expired || t.host.Event == nil {
		return
	}
	t.host.Event(ev)
}

func (t *acpTurn) finalText() string {
	t.eventMu.Lock()
	defer t.eventMu.Unlock()
	return t.resultText.String()
}

func (t *acpTurn) handleSessionUpdate(u acp.SessionUpdate) {
	t.eventMu.Lock()
	defer t.eventMu.Unlock()
	if t.expired {
		return
	}

	send := func(ev harness.Event) {
		if t.host.Event != nil {
			t.host.Event(ev)
		}
	}

	switch {
	case u.AgentMessageChunk != nil:
		if text := contentBlockText(u.AgentMessageChunk.Content); text != "" {
			t.resultText.WriteString(text)
			send(harness.Event{
				Type: harness.EventText,
				Text: text,
			})
		}

	case u.AgentThoughtChunk != nil:
		if text := contentBlockText(u.AgentThoughtChunk.Content); text != "" {
			send(harness.Event{
				Type:      harness.EventReasoning,
				Reasoning: text,
			})
		}

	case u.ToolCall != nil:
		tc := u.ToolCall
		args := marshalRawJSON(tc.RawInput)
		tracked := &trackedToolCall{
			kind: string(tc.Kind),
			name: tc.Title,
			args: args,
		}
		t.toolCalls[tc.ToolCallId] = tracked
		send(harness.Event{
			Type:     harness.EventToolCallStart,
			ToolID:   string(tc.ToolCallId),
			ToolName: tracked.name,
		})
		if tc.RawInput != nil {
			send(harness.Event{
				Type:     harness.EventToolCall,
				ToolID:   string(tc.ToolCallId),
				ToolName: tracked.name,
				ToolArgs: tracked.args,
			})
		}
		if tc.Status == acp.ToolCallStatusCompleted || tc.Status == acp.ToolCallStatusFailed {
			out := extractToolOutput(tc.RawOutput, tc.Content)
			send(harness.Event{
				Type:       harness.EventToolResult,
				ToolID:     string(tc.ToolCallId),
				ToolName:   tracked.name,
				ToolOutput: out,
				ToolError:  tc.Status == acp.ToolCallStatusFailed,
			})
		}

	case u.ToolCallUpdate != nil:
		upd := u.ToolCallUpdate
		tracked := t.toolCalls[upd.ToolCallId]
		if tracked == nil {
			tracked = &trackedToolCall{}
			t.toolCalls[upd.ToolCallId] = tracked
		}

		if upd.Kind != nil {
			tracked.kind = string(*upd.Kind)
		}
		callUpdated := false
		if upd.Title != nil && *upd.Title != "" && *upd.Title != tracked.name {
			tracked.name = *upd.Title
			callUpdated = true
		}
		if upd.RawInput != nil {
			tracked.args = marshalRawJSON(upd.RawInput)
			callUpdated = true
		}
		if callUpdated {
			send(harness.Event{
				Type:     harness.EventToolCall,
				ToolID:   string(upd.ToolCallId),
				ToolName: tracked.name,
				ToolArgs: tracked.args,
			})
		}

		isTerminal := upd.Status != nil && (*upd.Status == acp.ToolCallStatusCompleted || *upd.Status == acp.ToolCallStatusFailed)
		if !isTerminal && len(upd.Content) > 0 {
			if out := extractToolContent(upd.Content); out != "" {
				send(harness.Event{
					Type:       harness.EventToolOutput,
					ToolID:     string(upd.ToolCallId),
					ToolName:   tracked.name,
					ToolOutput: out,
				})
			}
		}

		if isTerminal {
			out := extractToolOutput(upd.RawOutput, upd.Content)
			send(harness.Event{
				Type:       harness.EventToolResult,
				ToolID:     string(upd.ToolCallId),
				ToolName:   tracked.name,
				ToolOutput: out,
				ToolError:  *upd.Status == acp.ToolCallStatusFailed,
			})
		}

	case u.Plan != nil:
		entries := make([]harness.PlanEntry, 0, len(u.Plan.Entries))
		for _, e := range u.Plan.Entries {
			entries = append(entries, harness.PlanEntry{
				Content:  e.Content,
				Status:   string(e.Status),
				Priority: string(e.Priority),
			})
		}
		send(harness.Event{
			Type: harness.EventPlan,
			Plan: entries,
		})

	case u.UsageUpdate != nil:
		ev := harness.Event{
			Type:        harness.EventContextUsage,
			ContextUsed: u.UsageUpdate.Used,
			ContextSize: u.UsageUpdate.Size,
		}
		if u.UsageUpdate.Cost != nil && (u.UsageUpdate.Cost.Currency == "" || strings.EqualFold(u.UsageUpdate.Cost.Currency, "USD")) {
			cost := u.UsageUpdate.Cost.Amount
			ev.SessionCost = &cost
		}
		send(ev)
	}
}

func mapACPUsage(u *acp.Usage) *harness.Usage {
	if u == nil {
		return nil
	}
	out := &harness.Usage{
		InputTokens:  u.InputTokens,
		OutputTokens: u.OutputTokens,
	}
	if u.CachedReadTokens != nil {
		out.CacheReadInputTokens = *u.CachedReadTokens
	}
	if u.CachedWriteTokens != nil {
		out.CacheCreationInputTokens = *u.CachedWriteTokens
	}
	return out
}

func contentBlockText(block acp.ContentBlock) string {
	if block.Text != nil {
		return block.Text.Text
	}
	return ""
}

func marshalRawJSON(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

func extractToolOutput(rawOutput any, content []acp.ToolCallContent) string {
	if out := extractToolContent(content); out != "" {
		return out
	}
	return marshalRawJSON(rawOutput)
}

func extractToolContent(content []acp.ToolCallContent) string {
	if len(content) == 0 {
		return ""
	}
	var parts []string
	for _, c := range content {
		switch {
		case c.Content != nil:
			if text := contentBlockText(c.Content.Content); text != "" {
				parts = append(parts, text)
			}
		case c.Diff != nil:
			parts = append(parts, fmt.Sprintf("diff %s:\n%s", c.Diff.Path, c.Diff.NewText))
		}
	}
	return strings.Join(parts, "\n")
}
