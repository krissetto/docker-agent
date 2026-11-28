package runtime

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/harness"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

func (r *LocalRuntime) runHarnessAgent(ctx context.Context, sess *session.Session, a *agent.Agent, events EventSink) string {
	ctx, span := r.startSpan(ctx, "runtime.harness", trace.WithAttributes(traceAttributesForHarness(sess, a)...))
	defer span.End()

	cfg := harnessConfigFor(ctx, a)
	provider, err := r.newHarnessProvider(cfg)
	if err != nil {
		msg := fmt.Sprintf("failed to configure harness: %v", err)
		events.Emit(ErrorWithCodeForSession(sess.ID, ErrorCodeModelError, msg))
		r.notifyError(ctx, a, sess.ID, msg)
		span.RecordError(err)
		span.SetStatus(codes.Error, "harness configuration error")
		return turnEndReasonError
	}

	var presentation []chat.AssistantPart
	var presentationText chat.AssistantTextAppender
	// Session transports may emit permission prompts concurrently with streamed events.
	var presentationMu sync.Mutex
	liveEvents := events
	events = EventSinkFunc(func(event Event) {
		presentationMu.Lock()
		defer presentationMu.Unlock()
		presentation = capturePresentation(&presentationText, presentation, event)
		liveEvents.Emit(event)
	})
	opener, persistent := useHarnessSessions(cfg, provider)
	binding := r.harnessBindingFor(ctx, sess, a, cfg)
	if binding.err != nil {
		events.Emit(ErrorWithCodeForSession(sess.ID, ErrorCodeModelError, binding.err.Error()))
		r.notifyError(ctx, a, sess.ID, binding.err.Error())
		span.RecordError(binding.err)
		span.SetStatus(codes.Error, "ACP workspace unavailable")
		return turnEndReasonError
	}

	modelID := agentModelLabel(ctx, a)
	events.Emit(AgentInfo(a.Name(), modelID, a.Description(), a.WelcomeMessage()))

	endReason := turnEndReasonNormal
	defer func() {
		if ctx.Err() != nil && endReason == turnEndReasonNormal {
			endReason = turnEndReasonCanceled
		}
		r.executeTurnEndHooks(context.WithoutCancel(ctx), sess, a, endReason, events)
	}()

	// Harnesses accept one user prompt; run lifecycle hooks but do not forward injected instructions.
	r.executeTurnStartHooks(ctx, sess, a, events)
	harnessSessionID := sess.AttributesSnapshot()[binding.attribute]
	messages := harnessInputMessages(sess, harnessSessionID, persistent)
	stop, msg, rewritten := r.executeBeforeLLMCallHooks(ctx, sess, a, modelID, 1, messages)
	if stop {
		slog.WarnContext(ctx, "before_llm_call hook signalled run termination",
			"agent", a.Name(), "session_id", sess.ID, "reason", msg)
		r.emitHookDrivenShutdown(ctx, a, sess, msg, events)
		endReason = turnEndReasonHookBlocked
		return endReason
	}
	if rewritten != nil {
		messages = rewritten
	}
	// Harness labels are not models.dev identities and carry no resolved
	// capabilities; capability-gated transforms skip on nil.
	messages = r.applyBeforeLLMCallTransforms(ctx, sess, a, modelID, nil, messages)
	messages, err = r.applyMessagePolicies(ctx, sess, a, modelID, nil, messages)
	if err != nil {
		msg := err.Error()
		events.Emit(ErrorWithCodeForSession(sess.ID, ErrorCodeModelError, msg))
		r.notifyError(ctx, a, sess.ID, msg)
		endReason = turnEndReasonError
		return endReason
	}
	formatPrompt := harnessPrompt
	if persistent {
		formatPrompt = acpHarnessPrompt
	}
	prompt := strings.TrimSpace(formatPrompt(messages))
	if prompt == "" {
		msg := "cannot run external harness without a user prompt"
		events.Emit(ErrorWithCodeForSession(sess.ID, ErrorCodeModelError, msg))
		r.notifyError(ctx, a, sess.ID, msg)
		span.SetStatus(codes.Error, "harness prompt is empty")
		endReason = turnEndReasonError
		return endReason
	}
	var streamed strings.Builder
	var finalResult string
	var usage *chat.Usage
	var cost float64
	var sessionCost *float64
	var stopReason string
	var contextUsed, contextSize int64
	toolOutputs := make(map[string]string)
	toolCallSeq := 0
	pendingToolCalls := make(map[string]harnessToolCall)
	startToolCall := func(ev harness.Event) harnessToolCall {
		toolCallSeq++
		pending := newHarnessToolCall(toolCallSeq, ev, "")
		pendingToolCalls[pending.key] = pending
		events.Emit(PartialToolCall(pending.call, pending.definition, a.Name()))
		return pending
	}
	emitToolCallDelta := func(ev harness.Event) {
		if ev.ToolArgs == "" {
			return
		}
		pending, ok := pendingToolCallForEvent(pendingToolCalls, ev)
		if !ok {
			if ev.ToolName == "" {
				return
			}
			pending = startToolCall(ev)
		}
		events.Emit(PartialToolCall(tools.ToolCall{
			ID:   pending.call.ID,
			Type: pending.call.Type,
			Function: tools.FunctionCall{
				Name:      pending.call.Function.Name,
				Arguments: ev.ToolArgs,
			},
		}, tools.Tool{}, a.Name()))
	}
	completeToolCall := func(ev harness.Event) {
		pending, ok := pendingToolCallForEvent(pendingToolCalls, ev)
		if !ok {
			return
		}
		result := harnessToolResult(ev)
		if persistent {
			// Session transports report real outputs; never invent a completion summary.
			result = &tools.ToolCallResult{Output: ev.ToolOutput, IsError: ev.ToolError}
		}
		events.Emit(ToolCallResponse(pending.call.ID, pending.definition, result, result.Output, a.Name()))
		delete(pendingToolCalls, pending.key)
	}
	completeRemainingToolCalls := func(result *tools.ToolCallResult) {
		if result == nil {
			return
		}
		for key, pending := range pendingToolCalls {
			events.Emit(ToolCallResponse(pending.call.ID, pending.definition, result, result.Output, a.Name()))
			delete(pendingToolCalls, key)
		}
	}

	// One assistant message per harness run: its chunks and its persisted message share it.
	messageID := uuid.NewString()
	var reportedHarnessSessionID string
	handleEvent := func(ev harness.Event) {
		switch ev.Type {
		case harness.EventSessionID:
			reportedHarnessSessionID = strings.TrimSpace(ev.SessionID)
		case harness.EventText:
			if ev.Text == "" {
				return
			}
			// Session transports stream true chunks: a repeated chunk ("ha", "ha") is content.
			if !persistent && isHarnessReplayText(streamed.String(), ev.Text) {
				return
			}
			streamed.WriteString(ev.Text)
			events.Emit(AgentChoice(a.Name(), sess.ID, ev.Text, messageID))
		case harness.EventReasoning:
			if ev.Reasoning != "" {
				events.Emit(AgentChoiceReasoning(a.Name(), sess.ID, ev.Reasoning, messageID))
			}
		case harness.EventToolCallStart:
			startToolCall(ev)
		case harness.EventToolCallDelta:
			emitToolCallDelta(ev)
		case harness.EventToolCall:
			if shouldSkipHarnessToolCall(ev) {
				return
			}
			if pending, ok := pendingToolCallForEvent(pendingToolCalls, ev); ok {
				if arguments := harnessToolCallArguments(ev); arguments != "" {
					pending.call.Function.Arguments = arguments
					pendingToolCalls[pending.key] = pending
				}
				events.Emit(ToolCall(pending.call, pending.definition, a.Name()))
				return
			}
			toolCallSeq++
			pending := newHarnessToolCall(toolCallSeq, ev, harnessToolCallArguments(ev))
			pendingToolCalls[pending.key] = pending
			events.Emit(ToolCall(pending.call, pending.definition, a.Name()))
		case harness.EventToolResult:
			completeToolCall(ev)
		case harness.EventToolOutput:
			pending, ok := pendingToolCallForEvent(pendingToolCalls, ev)
			if !ok || ev.ToolOutput == "" {
				return
			}
			if delta := harnessOutputDelta(toolOutputs[pending.key], ev.ToolOutput); delta != "" {
				events.Emit(ToolCallOutput(pending.call.ID, pending.definition, delta, a.Name()))
			}
			toolOutputs[pending.key] = ev.ToolOutput
		case harness.EventPlan:
			events.Emit(HarnessPlan(sess.ID, a.Name(), ev.Plan))
		case harness.EventContextUsage:
			if ev.ContextSize > 0 || ev.ContextUsed > 0 {
				contextUsed, contextSize = int64(ev.ContextUsed), int64(ev.ContextSize)
				u := SessionUsage(sess, contextSize, a.CompactionThreshold())
				// The owner recomputes context length from these counters on commit.
				u.InputTokens = harnessContextInput(contextUsed, u.OutputTokens)
				u.ContextLength = u.InputTokens + u.OutputTokens
				events.Emit(NewTokenUsageEvent(sess.ID, a.Name(), u))
			}
		case harness.EventResult:
			if ev.Result != "" {
				finalResult = ev.Result
			}
			if ev.Usage != nil {
				usage = harnessUsage(ev.Usage)
				cost = ev.Usage.TotalCostUSD
			}
			if ev.StopReason != "" {
				stopReason = ev.StopReason
			}
		}
		if ev.SessionCost != nil {
			c := *ev.SessionCost
			sessionCost = &c
		}
	}
	var borrowed *borrowedHarnessSession
	var costBaseline *float64
	switch {
	case persistent:
		borrowed, err = r.acquireHarnessSession(ctx, sess, a, opener, binding, harnessSessionID)
		if err != nil {
			break
		}
		costBaseline = borrowed.live.cost
		// Persist the conversation as soon as it is open, so a failed or
		// canceled turn resumes instead of starting a duplicate conversation.
		// A cold resume already holds the durable ID and writes nothing.
		if id := strings.TrimSpace(borrowed.live.session.ID()); id != "" && id != harnessSessionID {
			if perr := r.storeHarnessSessionID(context.WithoutCancel(ctx), sess, binding.attribute, id); perr != nil {
				// Prompting an unrecorded conversation would orphan it on the next restart.
				borrowed.finish(ctx, true)
				err = fmt.Errorf("cannot record harness session %s: %w", id, perr)
				break
			}
			harnessSessionID = id
		}
		err = r.promptHarnessSession(ctx, sess, a, borrowed.live.session, prompt, events, handleEvent)
		if sessionCost != nil {
			borrowed.live.cost = sessionCost
		}
		borrowed.finish(ctx, false)
	case harnessSessionID == "":
		err = provider.Run(ctx, prompt, handleEvent)
	default:
		err = provider.Resume(ctx, harnessSessionID, prompt, handleEvent)
	}
	if err == nil && persistent && (stopReason == harnessStopCancelled || ctx.Err() != nil) {
		err = context.Canceled
	}
	if err != nil {
		if ctx.Err() != nil || stopReason == harnessStopCancelled {
			completeRemainingToolCalls(tools.ResultError("External harness was canceled."))
			span.RecordError(ctx.Err())
			span.SetStatus(codes.Error, "harness canceled")
			endReason = turnEndReasonCanceled
			return endReason
		}
		msg := fmt.Sprintf("harness %s failed: %v", provider.Name(), err)
		completeRemainingToolCalls(tools.ResultError(msg))
		events.Emit(ErrorWithCodeForSession(sess.ID, ErrorCodeModelError, msg))
		r.notifyError(ctx, a, sess.ID, msg)
		span.RecordError(err)
		span.SetStatus(codes.Error, "harness run error")
		endReason = turnEndReasonError
		return endReason
	}
	if reportedHarnessSessionID != "" && reportedHarnessSessionID != harnessSessionID {
		r.rememberHarnessSessionID(ctx, sess, a, binding.attribute, reportedHarnessSessionID)
	}
	if persistent && sessionCost != nil {
		if turnCost, ok := harnessTurnCost(costBaseline, sessionCost); ok {
			cost = turnCost
		}
		r.rememberHarnessCost(ctx, sess, a, binding, *sessionCost)
	}

	if persistent {
		completeRemainingToolCalls(harnessToolUnreportedResult())
	} else {
		completeRemainingToolCalls(harnessToolCompletedResult())
	}

	content := strings.TrimSpace(streamed.String())
	if content == "" && strings.TrimSpace(finalResult) != "" {
		content = strings.TrimSpace(finalResult)
		events.Emit(AgentChoice(a.Name(), sess.ID, content, messageID))
	}
	if content == "" {
		content = strings.TrimSpace(finalResult)
	}

	// A harness reports its own TotalCostUSD, which the harness
	// library defaults to 0 whenever the harness output omits a cost
	// (e.g. the codex harness never reports one). That 0 is
	// indistinguishable from a genuinely free call, so — to avoid
	// telling a cost ledger that a billed turn was free — surface cost
	// only when the harness reported a non-zero value and leave it nil
	// (unpriced) otherwise. This keeps the wire contract honest: a
	// present cost is always a real reported figure.
	var hookCost *float64
	if cost != 0 {
		c := cost
		hookCost = &c
	}
	finishReason := harnessFinishReason(stopReason)
	if finishReason == chat.FinishReasonRefusal {
		events.Emit(Warning("The external harness refused to continue this turn.", a.Name()))
	}
	r.executeAfterLLMCallHooks(ctx, sess, a, modelID, content, usage, hookCost)
	presentationMu.Lock()
	parts := slices.Clone(presentation)
	presentationMu.Unlock()
	r.recordHarnessTurn(sess, a, harnessTurnRecord{content: content, modelID: modelID, usage: usage, cost: cost, presentation: parts, messageID: messageID, finishReason: finishReason, contextUsed: contextUsed, contextSize: contextSize}, events)
	r.executeStopHooks(ctx, sess, a, content, events)

	span.SetAttributes(attribute.Int("content.length", len(content)))
	span.SetStatus(codes.Ok, "harness completed")
	return endReason
}

func agentModelLabel(ctx context.Context, a *agent.Agent) string {
	if a == nil {
		return ""
	}
	if a.HasHarness() {
		return harnessLabel(a.Harness())
	}
	return getAgentModelID(ctx, a).String()
}

func traceAttributesForHarness(sess *session.Session, a *agent.Agent) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String("agent", a.Name()),
		attribute.String("session.id", sess.ID),
		attribute.String("harness.type", a.Harness().Type),
	}
}

type harnessToolCall struct {
	key        string
	call       tools.ToolCall
	definition tools.Tool
}

func newHarnessToolCall(seq int, ev harness.Event, arguments string) harnessToolCall {
	name := ev.ToolName
	if name == "" {
		name = "tool"
	}
	key := harnessToolEventID(ev)
	callID := key
	if callID == "" {
		callID = fmt.Sprintf("harness-%d", seq)
		key = callID
	} else {
		callID = "harness-" + callID
	}
	return harnessToolCall{
		key: key,
		call: tools.ToolCall{
			ID:   callID,
			Type: "function",
			Function: tools.FunctionCall{
				Name:      name,
				Arguments: arguments,
			},
		},
		definition: tools.Tool{
			Name:        name,
			Category:    "harness",
			Description: "Tool call reported by an external coding harness",
		},
	}
}

func pendingToolCallForEvent(pending map[string]harnessToolCall, ev harness.Event) (harnessToolCall, bool) {
	key := harnessToolEventID(ev)
	if key != "" {
		pending, ok := pending[key]
		return pending, ok
	}
	if len(pending) != 1 {
		return harnessToolCall{}, false
	}
	for _, pending := range pending {
		return pending, true
	}
	return harnessToolCall{}, false
}

func harnessToolResult(ev harness.Event) *tools.ToolCallResult {
	output := ev.ToolOutput
	if output == "" {
		output = "Completed by external harness."
	}
	if ev.ToolError {
		return tools.ResultError(output)
	}
	return tools.ResultSuccess(output)
}

// harnessToolUnreportedResult closes a session-transport tool call whose
// terminal status the harness never reported; it claims neither outcome.
func harnessToolUnreportedResult() *tools.ToolCallResult {
	return &tools.ToolCallResult{Output: "The external harness did not report this tool call's outcome."}
}

// harnessContextInput is the input counter that makes input+output equal the
// harness-reported context window, so projections derive the reported value.
func harnessContextInput(contextUsed, output int64) int64 {
	return max(contextUsed-output, 0)
}

func harnessToolCompletedResult() *tools.ToolCallResult {
	return tools.ResultSuccess("Completed by external harness.")
}

func harnessToolCallArguments(ev harness.Event) string {
	args := strings.TrimSpace(ev.ToolArgs)
	if args == "" {
		return ""
	}
	var obj map[string]any
	if json.Unmarshal([]byte(args), &obj) == nil {
		return args
	}
	wrapped, _ := json.Marshal(map[string]string{"input": ev.ToolArgs})
	return string(wrapped)
}

func shouldSkipHarnessToolCall(ev harness.Event) bool {
	return strings.TrimSpace(ev.ToolName) != "" && strings.TrimSpace(ev.ToolArgs) == "" && harnessToolEventID(ev) == ""
}

func isHarnessReplayText(existing, next string) bool {
	if existing == "" || next == "" {
		return false
	}
	existing = normalizeHarnessText(existing)
	next = normalizeHarnessText(next)
	return next == existing
}

func normalizeHarnessText(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
}

func harnessToolEventID(ev harness.Event) string {
	return ev.ToolID
}

func harnessUsage(u *harness.Usage) *chat.Usage {
	if u == nil {
		return nil
	}
	return &chat.Usage{
		InputTokens:       int64(u.InputTokens),
		OutputTokens:      int64(u.OutputTokens),
		CachedInputTokens: int64(u.CacheReadInputTokens),
		CacheWriteTokens:  int64(u.CacheCreationInputTokens),
	}
}

func (r *LocalRuntime) recordHarnessAssistantMessage(sess *session.Session, a *agent.Agent, content, modelID string, usage *chat.Usage, cost float64, presentation []chat.AssistantPart, messageID string, events EventSink) {
	r.recordHarnessTurn(sess, a, harnessTurnRecord{content: content, modelID: modelID, usage: usage, cost: cost, presentation: presentation, messageID: messageID}, events)
}

type harnessTurnRecord struct {
	content, modelID         string
	usage                    *chat.Usage
	cost                     float64
	presentation             []chat.AssistantPart
	messageID                string
	finishReason             chat.FinishReason
	contextUsed, contextSize int64
}

func (r *LocalRuntime) recordHarnessTurn(sess *session.Session, a *agent.Agent, rec harnessTurnRecord, events EventSink) {
	content, modelID, usage, cost, presentation, messageID := rec.content, rec.modelID, rec.usage, rec.cost, rec.presentation, rec.messageID
	finishReason := cmp.Or(rec.finishReason, chat.FinishReasonStop)
	if strings.TrimSpace(content) == "" && usage == nil && len(presentation) == 0 {
		return
	}

	msg := chat.Message{
		MessageID:    messageID,
		Role:         chat.MessageRoleAssistant,
		Content:      content,
		Presentation: presentation,
		CreatedAt:    r.now().Format(time.RFC3339),
		Usage:        usage,
		Model:        modelID,
		Cost:         cost,
		FinishReason: finishReason,
	}
	if strings.TrimSpace(content) == "" && usage == nil && len(presentation) > 0 {
		message := session.NewAgentMessage(a.Name(), &msg)
		message.DisplayOnly = true
		pos := sess.AddMessageAt(message)
		events.Emit(MessageAddedAt(sess.ID, message, a.Name(), pos))
	} else {
		addAgentMessage(sess, a, &msg, events)
	}

	if usage == nil {
		return
	}
	input := usage.InputTokens + usage.CachedInputTokens + usage.CacheWriteTokens
	if rec.contextUsed > 0 {
		// A harness-reported context window is authoritative over per-turn token counts.
		input = harnessContextInput(rec.contextUsed, usage.OutputTokens)
	}
	sess.SetUsage(input, usage.OutputTokens)
	msgUsage := &MessageUsage{
		Usage:        *usage,
		Cost:         cost,
		Model:        modelID,
		FinishReason: finishReason,
	}
	usageEvent := SessionUsage(sess, rec.contextSize, a.CompactionThreshold())
	usageEvent.LastMessage = msgUsage
	events.Emit(NewTokenUsageEvent(sess.ID, a.Name(), usageEvent))
	if shouldWarnOnCacheMiss(sess, msgUsage) {
		events.Emit(Warning("This agent turn did not use the prompt cache.", a.Name()))
	}
}

func harnessSessionAttributeKey(sess *session.Session, a *agent.Agent) string {
	return fmt.Sprintf("docker-agent.harness.session.%s.%s.%s", sess.ID, a.Name(), harnessLabel(a.Harness()))
}

func harnessSessionIDFor(sess *session.Session, a *agent.Agent) string {
	return sess.AttributesSnapshot()[harnessSessionAttributeKey(sess, a)]
}

func (r *LocalRuntime) storeHarnessSessionID(ctx context.Context, sess *session.Session, attribute, harnessSessionID string) error {
	return r.commitSessionAttribute(ctx, sess, attribute, harnessSessionID)
}

func (r *LocalRuntime) rememberHarnessSessionID(ctx context.Context, sess *session.Session, a *agent.Agent, attribute, harnessSessionID string) {
	if err := r.storeHarnessSessionID(ctx, sess, attribute, harnessSessionID); err != nil {
		slog.WarnContext(ctx, "Failed to persist harness session ID", "session_id", sess.ID, "agent", a.Name(), "error", err)
	}
}

// harnessInputMessages selects the messages to use as the harness prompt.
// On resume (harnessSessionID != "") only the latest non-implicit user turn is
// sent; the harness already holds prior context from its own session.
// On a fresh session (harnessSessionID == "") the full delegated context is
// included — system/task message plus all user messages — because the harness
// receives no system prompt of its own and the task can only arrive via prompt.
func harnessInputMessages(sess *session.Session, harnessSessionID string, acp bool) []chat.Message {
	if harnessSessionID != "" {
		return latestUserTurn(sess, acp)
	}
	return freshHarnessMessages(sess, acp)
}

// latestUserTurn returns the most recent non-implicit user message, used on
// resume turns where the harness already holds the preceding context.
func latestUserTurn(sess *session.Session, acp bool) []chat.Message {
	for _, item := range slices.Backward(sess.MessagesSnapshot()) {
		if item.Message != nil && !item.Message.Implicit && (!acp || !item.Message.Pending) && item.Message.Message.Role == chat.MessageRoleUser {
			return []chat.Message{item.Message.Message}
		}
	}
	return nil
}

// freshHarnessMessages collects the full delegated context for a new harness
// session: all system and user messages (including implicit ones) in order,
// plus prior assistant replies so a harness that takes over after an agent
// switch or a fork sees the conversation it joins. Pending and display-only
// entries are not provider input and are skipped.
// Returns nil when the session contains no meaningful content — i.e. only an
// implicit filler with no system/task message and no real user text — so the
// empty-prompt guard in runHarnessAgent can still catch that degenerate case.
func freshHarnessMessages(sess *session.Session, acp bool) []chat.Message {
	var msgs []chat.Message
	hasMeaningful := false
	for _, item := range sess.MessagesSnapshot() {
		if item.Message == nil {
			continue
		}
		if acp && (item.Message.Pending || item.Message.DisplayOnly) {
			continue
		}
		msg := item.Message.Message
		switch msg.Role {
		case chat.MessageRoleAssistant:
			if acp && strings.TrimSpace(msg.Content) != "" {
				msgs = append(msgs, chat.Message{Role: msg.Role, Content: msg.Content})
			}
		case chat.MessageRoleSystem:
			msgs = append(msgs, msg)
			hasMeaningful = true
		case chat.MessageRoleUser:
			msgs = append(msgs, msg)
			if !item.Message.Implicit {
				hasMeaningful = true
			}
		}
	}
	if !hasMeaningful {
		return nil
	}
	return msgs
}

// harnessHistoryBudget bounds the replayed conversation seeding a fresh harness session.
const harnessHistoryBudget = 64 << 10

func harnessPrompt(messages []chat.Message) string {
	var parts []string
	for _, message := range messages {
		if content := harnessMessageContent(message); content != "" {
			parts = append(parts, content)
		}
	}
	return strings.Join(parts, "\n\n")
}

// A new ACP session receives bounded conversation context on fork or agent switch.
func acpHarnessPrompt(messages []chat.Message) string {
	if !slices.ContainsFunc(messages, func(m chat.Message) bool { return m.Role == chat.MessageRoleAssistant }) {
		return harnessPrompt(messages)
	}
	var instructions, history []string
	current := ""
	lastUser := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == chat.MessageRoleUser {
			lastUser = i
			break
		}
	}
	for i, message := range messages {
		content := harnessMessageContent(message)
		if content == "" {
			continue
		}
		switch {
		case message.Role == chat.MessageRoleSystem:
			instructions = append(instructions, content)
		case i == lastUser:
			current = content
		case message.Role == chat.MessageRoleAssistant:
			history = append(history, "Assistant:\n"+content)
		default:
			history = append(history, "User:\n"+content)
		}
	}
	size, keep := 0, len(history)
	for keep > 0 && size+len(history[keep-1]) <= harnessHistoryBudget {
		size += len(history[keep-1])
		keep--
	}
	parts := instructions
	if keep < len(history) {
		transcript := history[keep:]
		header := "Conversation so far:"
		if keep > 0 {
			header = "Conversation so far (earlier messages omitted):"
		}
		parts = append(parts, header+"\n\n"+strings.Join(transcript, "\n\n"))
	}
	if current != "" {
		parts = append(parts, "Current request:\n"+current)
	}
	return strings.Join(parts, "\n\n")
}

func harnessMessageContent(msg chat.Message) string {
	var parts []string
	if msg.Content != "" {
		parts = append(parts, msg.Content)
	}
	for _, part := range msg.MultiContent {
		switch part.Type {
		case chat.MessagePartTypeText:
			if part.Text != "" {
				parts = append(parts, part.Text)
			}
		case chat.MessagePartTypeFile:
			if part.File != nil && part.File.Path != "" {
				parts = append(parts, "Attached file: "+part.File.Path)
			}
		case chat.MessagePartTypeImageURL:
			if part.ImageURL != nil && part.ImageURL.URL != "" {
				parts = append(parts, "Attached image: "+part.ImageURL.URL)
			}
		case chat.MessagePartTypeDocument:
			if part.Document == nil {
				continue
			}
			// Document metadata can originate from a provider or a persisted
			// session, so sanitize it before interpolating it into the prompt.
			safeName := chat.SanitizeDisplayName(part.Document.Name)
			if safeName == "" {
				safeName = fallbackDisplayName
			}
			if part.Document.Source.InlineText != "" {
				parts = append(parts, fmt.Sprintf("Attached document %s:\n%s", safeName, part.Document.Source.InlineText))
			} else {
				parts = append(parts, fmt.Sprintf("Attached document: %s (%s)", safeName, sanitizeMimeType(part.Document.MimeType)))
			}
		}
	}
	return strings.Join(parts, "\n\n")
}
