package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/compaction"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime/compactor"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
)

// compactionCharge is one piece of a compaction's own model spend: the usage
// of a summary call and its cost, nil when the runtime could not price it.
type compactionCharge struct {
	usage chat.Usage
	cost  *float64
}

// compactionSpendLog collects the spend of one compaction. The summary runs
// before the compaction settles, so its spend is charged to the parent's
// budgets only afterwards: charging mid-summary would cancel the run and
// could stop the summary before its result is persisted.
type compactionSpendLog struct {
	mu      sync.Mutex
	charges []compactionCharge
	// active is the time the summary strategy took, on the parent's clock.
	active time.Duration
}

func (l *compactionSpendLog) record(c compactionCharge) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.charges = append(l.charges, c)
}

func (l *compactionSpendLog) setActive(d time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.active = d
}

func (l *compactionSpendLog) settled() ([]compactionCharge, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]compactionCharge(nil), l.charges...), l.active
}

// chargeCompactionSpend charges the compaction's spend to the budgets that
// govern sess, as ordinary model spend of agent a. The strategy's time is
// active time of the compaction, charged once, on the first charge.
func (r *LocalRuntime) chargeCompactionSpend(ctx context.Context, sess *session.Session, a *agent.Agent, spend *compactionSpendLog, events EventSink) {
	charges, active := spend.settled()
	if len(charges) == 0 {
		if active > 0 {
			r.recordBudgetForContext(ctx, sess, a, nil, nil, active, events)
		}
		return
	}
	for i, c := range charges {
		usage := c.usage
		var t time.Duration
		if i == 0 {
			t = active
		}
		r.recordBudgetForContext(ctx, sess, a, &usage, c.cost, t, events)
	}
}

// Compaction reasons reported to BeforeCompaction / AfterCompaction hooks.
const (
	compactionReasonThreshold = "threshold"
	compactionReasonOverflow  = "overflow"
	compactionReasonManual    = "manual"
)

// sessionCompactionEnabled reports whether automatic compaction (proactive
// threshold trigger, post-overflow recovery) is active for the given agent:
// the runtime-wide option ANDed with the agent's own `session_compaction`
// config. Manual /compact is intentionally not gated by either flag.
func (r *LocalRuntime) sessionCompactionEnabled(a *agent.Agent) bool {
	return r.sessionCompaction && a.SessionCompaction()
}

// doCompact orchestrates a session compaction. It is intentionally thin:
// the heavy lifting (extracting the conversation, running the LLM, computing
// the kept-tail boundary) lives in [pkg/runtime/compactor]; this function
// owns only what's runtime-private: hook dispatch, session mutation, event
// emission, and persistence.
//
// reason is one of [compactionReasonThreshold] (proactive threshold trigger),
// [compactionReasonOverflow] (post-overflow recovery) or
// [compactionReasonManual] (user-invoked /compact). It is forwarded to
// BeforeCompaction / AfterCompaction hooks.
//
// Hook integration:
//   - BeforeCompaction fires first. If a hook denies (Decision: "block"),
//     the runtime returns immediately without emitting any compaction
//     events; the conversation is left untouched.
//   - If a BeforeCompaction hook supplies a non-empty Summary in
//     HookSpecificOutput, the runtime applies that summary verbatim and
//     skips the LLM-based summarization entirely. The kept-tail policy
//     stays consistent across both paths via [compactor.ComputeFirstKeptEntry].
//   - AfterCompaction fires after the summary has been applied; it is
//     observational.
//
// If no hooks are configured for any of these events, control flow is
// behaviourally identical to the original, hookless implementation.
//
// Note: the runtime does NOT re-fire session_start with Source="compact".
// session_start hook output is held as transient context that is threaded
// into every model call (see [LocalRuntime.executeSessionStartHooks]), so
// env / cwd / OS info is automatically present after a compaction without
// any extra dispatch.
func (r *LocalRuntime) doCompact(ctx context.Context, sess *session.Session, a *agent.Agent, additionalPrompt, reason string, events EventSink) {
	contextLimit := r.compactionContextLimit(ctx, a)

	// before_compaction: hooks can veto or supply a custom summary.
	pre := r.executeBeforeCompactionHooks(ctx, sess, a, reason, contextLimit, events)
	if pre != nil && !pre.Allowed {
		slog.InfoContext(ctx, "Session compaction skipped by before_compaction hook",
			"session_id", sess.ID, "agent", a.Name(), "reason", reason,
			"hook_message", pre.Message,
		)
		return
	}

	slog.DebugContext(ctx, "Generating summary for session", "session_id", sess.ID, "reason", reason)
	events.Emit(SessionCompaction(sess.ID, "started", a.Name()))
	// outcome qualifies the terminal "completed" event: "applied" when a
	// summary was written to the session, "skipped" for no-ops (nothing
	// to compact, empty model output), "failed" when an error was
	// emitted. UIs use it to avoid announcing success for a compaction
	// that did nothing.
	outcome := CompactionOutcomeApplied
	defer func() {
		events.Emit(SessionCompactionCompleted(sess.ID, outcome, a.Name()))
	}()
	spend := &compactionSpendLog{}
	defer func() {
		r.chargeCompactionSpend(ctx, sess, a, spend, events)
	}()

	// Choose the strategy: a hook-supplied summary if before_compaction
	// returned one, otherwise the default LLM strategy.
	result := summaryFromHook(sess, a, pre, contextLimit)
	if result == nil {
		model := a.CompactionModel()
		if model == nil {
			model = a.Model(ctx)
		}
		if model != nil {
			config := model.BaseConfig().ModelConfig
			if config.IsImageOnly() {
				events.Emit(Warning("Compaction skipped: configure a text-capable compaction_model for an image-only model.", a.Name()))
				outcome = CompactionOutcomeSkipped
				return
			}
		}
		// An exhausted budget skips the model call. A hook-supplied summary
		// above is free and still applies.
		if breach := r.budgetBreachFor(ctx, sess, a); breach != nil {
			events.Emit(Warning(fmt.Sprintf("Compaction skipped: %s limit reached (used %s of %s).", breach.configPath(), breach.Used, breach.Max), a.Name()))
			outcome = CompactionOutcomeSkipped
			return
		}
		// Provider-native compaction, when the model opts in, replaces the LLM
		// strategy. A model that cannot honour the opt-in is a configuration
		// error, not a reason to fall back.
		strategyStarted := r.now()
		native, err := nativeCompactor(ctx, a)
		if err != nil {
			slog.ErrorContext(ctx, "Failed to generate session summary", "error", err)
			events.Emit(ErrorForSession(sess.ID, err.Error()))
			outcome = CompactionOutcomeFailed
			return
		}
		if native != nil {
			result, err = r.compactNatively(ctx, sess, a, native, additionalPrompt, spend, events)
		} else {
			if contextLimit <= 0 {
				slog.WarnContext(ctx, "Session compaction cannot run: summary model context window unknown", "session_id", sess.ID, "agent", a.Name())
				events.Emit(WarningForSession(sess.ID, unknownContextWindowMessage(ctx, a), a.Name()))
				outcome = CompactionOutcomeFailed
				return
			}
			result, err = compactor.RunLLM(ctx, compactor.LLMArgs{
				Session:          sess,
				Agent:            a,
				AdditionalPrompt: additionalPrompt,
				ContextLimit:     contextLimit,
				RunAgent: func(ctx context.Context, summaryAgent *agent.Agent, summarySession *session.Session) error {
					ctx = context.WithValue(ctx, outboundOriginKey{}, r.messageOrigin(sess, a, "compaction"))
					return r.runCompactionAgent(ctx, summaryAgent, summarySession, spend)
				},
			})
		}
		spend.setActive(r.now().Sub(strategyStarted))
		if err != nil {
			slog.ErrorContext(ctx, "Failed to generate session summary", "error", err)
			events.Emit(ErrorForSession(sess.ID, err.Error()))
			outcome = CompactionOutcomeFailed
			return
		}
		if result == nil {
			// Empty summary — bail without applying anything.
			outcome = CompactionOutcomeSkipped
			return
		}
	}

	// Capture the pre-compaction token counts so the after_compaction
	// hook can observe what was summarized ("compacted from X to Y").
	// We snapshot before applying the result because the apply step
	// resets sess.OutputTokens to 0 and replaces sess.InputTokens with
	// the new summary's estimated size.
	preInputTokens, preOutputTokens := sess.Usage()

	// Atomically persist metadata and summary before mutating the live session snapshot.
	// PersistCompaction updates the supplied session only after durable success.
	item := session.Item{
		Summary:        result.Summary,
		FirstKeptEntry: result.FirstKeptEntry,
		Cost:           result.Cost,
		Model:          result.Model,
		Usage:          summaryUsage(result),
		Compaction:     result.Compaction,
	}
	// The new epoch rewrites the prompt prefix anyway, so this is the one
	// cache-neutral moment to refresh recall; it commits with the summary.
	item = r.withCompactionRecallPin(ctx, sess, a, item)
	if err := r.persistCompactionEffect(ctx, sess, result.InputTokens, item); err != nil {
		slog.ErrorContext(ctx, "Failed to persist session compaction", "session_id", sess.ID, "error", err)
		events.Emit(ErrorForSession(sess.ID, fmt.Sprintf("Failed to persist session compaction: %v", err)))
		outcome = CompactionOutcomeFailed
		return
	}
	if result.Compaction != nil {
		// The provider block replaced the conversation, so the tool-deferral
		// baseline recorded against the old history no longer applies.
		r.toolDeferrals.Reset(sess.ID)
	}

	slog.DebugContext(ctx, "Generated session summary", "session_id", sess.ID, "summary_length", len(result.Summary))
	summaryEvent := SessionSummary(sess.ID, result.Summary, a.Name(), result.FirstKeptEntry, result.Cost, result.Model, summaryUsage(result))
	if e, ok := summaryEvent.(*SessionSummaryEvent); ok {
		e.persisted = true
	}
	events.Emit(summaryEvent)

	// after_compaction: observational. Fired only when a summary was
	// actually applied to the session. The hook receives the
	// pre-compaction token counts (what was summarized) so observability
	// handlers can compute "compacted from X to Y"; the new (lower)
	// counts live on sess.InputTokens / sess.OutputTokens after this
	// returns and are exposed via the next TokenUsageEvent.
	r.executeAfterCompactionHooks(ctx, sess, a, reason, contextLimit, preInputTokens, preOutputTokens, result.Summary, events)
}

// summaryUsage lifts a result's usage into the *chat.Usage form session
// items and events carry, mapping the zero value (hook-supplied summaries,
// no LLM call) to nil so nothing pretends tokens were consumed.
func summaryUsage(result *compactor.Result) *chat.Usage {
	if result.Usage == (chat.Usage{}) {
		return nil
	}
	usage := result.Usage
	return &usage
}

// summaryFromHook lifts a before_compaction hook's Summary verdict into
// a [compactor.Result] that the runtime can apply with the same code
// path as the LLM strategy. Returns nil when no hook supplied a
// summary (the caller then falls through to [compactor.RunLLM]).
//
// The hook only contributes the summary text; the runtime fills in the
// kept-tail boundary (matching the LLM path's policy) and estimates the
// summary's token count for session bookkeeping. The Result.Cost is
// left at its zero value because no LLM call ran — the hook produced
// the summary itself, so there's nothing to bill.
func summaryFromHook(sess *session.Session, a *agent.Agent, pre *hooks.Result, contextLimit int64) *compactor.Result {
	if pre == nil || pre.Summary == "" {
		return nil
	}
	slog.Debug("Using compaction summary from before_compaction hook",
		"session_id", sess.ID, "agent", a.Name(), "summary_length", len(pre.Summary))
	return &compactor.Result{
		Summary:        pre.Summary,
		FirstKeptEntry: compactor.ComputeFirstKeptEntry(sess, contextLimit),
		// Estimate the summary's token count for session bookkeeping;
		// no LLM was called so Cost stays at the zero value.
		InputTokens: compaction.EstimateMessageTokens(&chat.Message{
			Role:    chat.MessageRoleAssistant,
			Content: pre.Summary,
		}),
	}
}

// compactionContextLimit returns the context-window limit of the model that
// generates the summary: the dedicated compaction model when one is
// configured, otherwise the agent's own model. Returns 0 when it can't be
// resolved. Failure is non-fatal: a before_compaction hook may supply its own
// summary and never need the model definition. The LLM strategy itself
// enforces ContextLimit > 0.
//
// See [LocalRuntime.resolveContextLimit] for the resolution order; we
// pass the cloned summary-call provider so its provider_opts (which
// match the underlying model) are considered.
func (r *LocalRuntime) compactionContextLimit(ctx context.Context, a *agent.Agent) int64 {
	if a == nil {
		return 0
	}
	model := a.CompactionModel()
	if model == nil {
		model = a.Model(ctx)
	}
	if model == nil {
		return 0
	}
	summaryModel := provider.CloneWithOptions(ctx, model,
		options.WithStructuredOutput(nil),
		options.WithMaxTokens(compactor.MaxSummaryTokens),
	)
	return r.resolveContextLimit(ctx, summaryModel, summaryModel.ID())
}

// compactionSummaryModel returns the model that makes the summary call: the
// dedicated compaction model when one is configured, otherwise the agent's own.
func compactionSummaryModel(ctx context.Context, a *agent.Agent) provider.Provider {
	if m := a.CompactionModel(); m != nil {
		return m
	}
	return a.Model(ctx)
}

// unknownContextWindowMessage tells the user which model's context window is
// missing and how to declare it, without guessing a limit.
func unknownContextWindowMessage(ctx context.Context, a *agent.Agent) string {
	const fix = "Define that model in the models section with context_window set to its context window (inline provider/model references cannot set context_window), or point compaction_model at a model with a known context window."
	model := compactionSummaryModel(ctx, a)
	if model == nil {
		return "Session compaction failed: the summary model's context window is unknown. " + fix
	}
	if a.CompactionModel() != nil {
		return fmt.Sprintf("Session compaction failed: the compaction model %q has no known context window. %s", model.ID().String(), fix)
	}
	return fmt.Sprintf("Session compaction failed: model %q has no known context window, and it also runs the summary because no compaction_model is set. %s", model.ID().String(), fix)
}

// effectiveContextLimit returns the context budget the running session
// operates within: the primary model's window, capped by the dedicated
// compaction model's (smaller) window when one is configured. It drives both
// the proactive compaction trigger and the UI context gauge, so the gauge
// fills to the compaction threshold (~90% by default) right as compaction
// fires and the summary call can always ingest the conversation it must
// compact. This is the maintainers' resolution
// for issue #3241 for the case where the dedicated compaction model has the
// smaller context window.
//
// With no dedicated compaction model it is simply primaryLimit (behaviour
// unchanged). A non-positive compaction limit (an unresolvable compaction-model
// definition) falls back to primaryLimit so a misconfigured compaction model
// never suppresses compaction; conversely, when only the compaction model's
// window is resolvable (e.g. a local primary absent from the catalogue), that
// window is used so compaction still runs.
func (r *LocalRuntime) effectiveContextLimit(ctx context.Context, a *agent.Agent, primaryLimit int64) int64 {
	if a == nil || a.CompactionModel() == nil {
		return primaryLimit
	}
	compactionLimit := r.compactionContextLimit(ctx, a)
	if compactionLimit <= 0 {
		return primaryLimit
	}
	if primaryLimit <= 0 {
		return compactionLimit
	}
	return min(primaryLimit, compactionLimit)
}

// compactionCapAttribution resolves the identity of the agent's dedicated
// compaction model together with both models' context windows, for callers
// that need to attribute a possibly-capped effective context limit to the
// model that imposes it. Returns a zero compactionModel and zero limits when
// the agent has no dedicated compaction model configured.
func (r *LocalRuntime) compactionCapAttribution(ctx context.Context, a *agent.Agent, modelID modelsdev.ID) (compactionModel string, primaryLimit, compactionLimit int64) {
	if a == nil {
		return "", 0, 0
	}
	return r.compactionCapAttributionWithModel(ctx, a, a.Model(ctx), modelID)
}

func (r *LocalRuntime) compactionCapAttributionWithModel(ctx context.Context, a *agent.Agent, model provider.Provider, modelID modelsdev.ID) (compactionModel string, primaryLimit, compactionLimit int64) {
	if a == nil {
		return "", 0, 0
	}
	cm := a.CompactionModel()
	if cm == nil {
		return "", 0, 0
	}
	return cm.ID().String(), r.resolveContextLimit(ctx, model, modelID), r.compactionContextLimit(ctx, a)
}

// compactionCaps reports whether a dedicated compaction model's window
// actually reduces the effective context limit below the primary model's
// own window — the condition under which UIs should attribute the cap to
// the compaction model.
func compactionCaps(primaryLimit, compactionLimit int64) bool {
	return compactionLimit > 0 && compactionLimit < primaryLimit
}

// resolveContextLimit resolves the effective context window size for a
// model. Resolution order:
//
//  1. The declared model-level context_window, or DMR-only provider_opts.context_size.
//     This makes compaction work for uncatalogued custom models.
//  2. Otherwise, the provider's discovered runtime context window.
//  3. Otherwise, the models.dev catalogue limit looked up by id.
//  4. Otherwise, 0 (caller treats this as "can't compact").
func (r *LocalRuntime) resolveContextLimit(ctx context.Context, p provider.Provider, id modelsdev.ID) int64 {
	if n := declaredContextLimit(p); n > 0 {
		return n
	}
	if n := r.discoveredContextLimit(ctx, p); n > 0 {
		return n
	}
	m, err := r.modelsStore.GetModel(ctx, id)
	if err == nil && m != nil && m.Limit.Context > 0 {
		return int64(m.Limit.Context)
	}
	return 0
}

// declaredContextLimit returns configured capacity metadata for the resolved provider.
func declaredContextLimit(p provider.Provider) int64 {
	if p == nil {
		return 0
	}
	cfg := p.BaseConfig()
	return cfg.ModelConfig.EffectiveContextWindow()
}

// runCompactionAgent runs an agent against a sub-session for compaction.
// It is the runtime-side glue [pkg/runtime/compactor] invokes via callback,
// which avoids creating an import cycle on [pkg/runtime].
//
// The sub-runtime inherits the parent's model store so the summary call is
// priced from the same catalogue as every other call — otherwise the
// compaction cost recorded on the summary item would silently be 0 whenever
// the default lazy store cannot price the model the configured store can.
//
// The summary's spend is recorded into spend rather than charged here; see
// [compactionSpendLog].
func (r *LocalRuntime) runCompactionAgent(ctx context.Context, a *agent.Agent, sess *session.Session, spend *compactionSpendLog) (retErr error) {
	origin, ok := ctx.Value(outboundOriginKey{}).(outboundOrigin)
	if !ok || origin.sessionID == "" || origin.agentName == "" {
		for _, policy := range r.mandatoryMessagePolicies() {
			if policy.policy {
				return errors.New("compaction requires an originating session and agent")
			}
		}
	}
	t := team.New(team.WithAgents(a))
	policies := make([]registeredTransform, 0, len(r.mandatoryMessagePolicies()))
	for _, transform := range r.mandatoryMessagePolicies() {
		if transform.policy {
			policies = append(policies, transform)
		}
	}
	rt, err := New(ctx, t, WithSessionCompaction(false), WithModelStore(r.modelsStore), func(child *LocalRuntime) {
		child.transforms = append(child.transforms, policies...)
		child.compactionSpend = spend
	})
	if err != nil {
		return err
	}
	supervisor := NewSessionRuntimeSupervisor(rt)
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		retErr = errors.Join(retErr, supervisor.Shutdown(cleanupCtx))
	}()

	seed := sess.Clone()
	seed.NonInteractive = true
	handle, err := supervisor.Runtime().CreateSession(ctx, seed, SessionBinding{AgentName: a.Name()})
	if err != nil {
		return err
	}
	// The compactor already supplied the final user prompt; retry adds no input.
	submission, err := handle.Submit(ctx, TurnInput{Retry: true})
	if err != nil {
		return err
	}
	if err := handle.AwaitTurn(ctx, submission.TurnID); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, cancelErr := handle.Cancel(cleanupCtx, submission.TurnID)
		return errors.Join(err, cancelErr, supervisor.Shutdown(cleanupCtx))
	}
	status, err := handle.Status(ctx)
	if err != nil {
		return err
	}
	if status.LastError != "" {
		return errors.New(status.LastError)
	}
	snapshot, err := handle.Snapshot(ctx)
	if err != nil {
		return err
	}
	// Detached billing lives on message items; preserve the private seed's compatibility counter.
	snapshot.Cost = seed.Cost
	// Only the compactor's private result receives the detached transcript/accounting.
	sess.CommitCompactionFrom(snapshot)
	return nil
}
