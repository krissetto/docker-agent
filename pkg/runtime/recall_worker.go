package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/docker/docker-agent/pkg/memory"
	"github.com/docker/docker-agent/pkg/session"
)

const (
	defaultRecallPollInterval   = 2 * time.Second
	defaultRecallLeaseDuration  = 90 * time.Second
	defaultRecallAttemptTimeout = 45 * time.Second
	defaultRecallClaimLimit     = 1
	defaultRecallMaxAttempts    = 5
	defaultRecallBaseBackoff    = 2 * time.Second
	defaultRecallMaxBackoff     = 5 * time.Minute
)

type recallWorker struct {
	r *LocalRuntime

	workerID       string
	pollInterval   time.Duration
	leaseDuration  time.Duration
	attemptTimeout time.Duration
	claimLimit     int
	maxAttempts    int
	baseBackoff    time.Duration
	maxBackoff     time.Duration

	wakeCh   chan struct{}
	mu       sync.Mutex
	started  bool
	stopping bool
	cancel   context.CancelFunc
	doneCh   chan struct{}
	inFlight atomic.Int64
}

func newRecallWorker(r *LocalRuntime) *recallWorker {
	return &recallWorker{
		r:              r,
		workerID:       "recall-worker-" + uuid.NewString(),
		pollInterval:   defaultRecallPollInterval,
		leaseDuration:  defaultRecallLeaseDuration,
		attemptTimeout: defaultRecallAttemptTimeout,
		claimLimit:     defaultRecallClaimLimit,
		maxAttempts:    defaultRecallMaxAttempts,
		baseBackoff:    defaultRecallBaseBackoff,
		maxBackoff:     defaultRecallMaxBackoff,
		wakeCh:         make(chan struct{}, 1),
	}
}

// wakeRecallWorker sends a nonblocking wake signal to the background recall
// worker. It is safe to call before the worker starts or after it stops, and
// lazily starts the worker if recall is enabled.
func (r *LocalRuntime) wakeRecallWorker() {
	if r == nil || r.recallWorker == nil || r.sessionStore == nil {
		return
	}
	if _, ok := r.sessionStore.(session.RecallOutboxStore); !ok {
		return
	}
	r.recallWorker.start(r.lifetime())
	r.recallWorker.wake()
}

func (w *recallWorker) wake() {
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

func (r *LocalRuntime) validateRecallStoreCompatibility() error {
	if r == nil || r.team == nil {
		return nil
	}
	if r.sessionStore != nil {
		if _, ok := r.sessionStore.(session.RecallOutboxStore); ok {
			return nil
		}
	}
	for _, name := range r.team.AgentNames() {
		a, err := r.team.Agent(name)
		if err != nil || a == nil {
			continue
		}
		rc := a.Recall()
		if rc == nil || rc.Store == nil {
			continue
		}
		if rc.IndexChatHistory || rc.ExtractionModel != nil {
			return errors.Join(ErrUnsupported, errors.New("recall indexing/extraction requires a session store implementing session.RecallOutboxStore"))
		}
	}
	return nil
}

func (r *LocalRuntime) startRecallWorker() {
	if r == nil || r.recallWorker == nil || r.sessionStore == nil {
		return
	}
	if _, ok := r.sessionStore.(session.RecallOutboxStore); !ok {
		return
	}
	// Poll only when at least one agent has recall enabled.
	if len(r.recallWorker.activeScopeKeys()) == 0 {
		return
	}
	r.recallWorker.start(r.lifetime())
}

func (r *LocalRuntime) stopRecallWorker(ctx context.Context) error {
	if r == nil || r.recallWorker == nil {
		return nil
	}
	return r.recallWorker.stop(ctx)
}

func (w *recallWorker) start(parentCtx context.Context) {
	w.mu.Lock()
	if w.started || w.stopping {
		w.mu.Unlock()
		return
	}
	workerCtx, cancel := context.WithCancel(context.WithoutCancel(parentCtx))
	doneCh := make(chan struct{})
	w.cancel = cancel
	w.doneCh = doneCh
	w.started = true
	w.mu.Unlock()

	go func() {
		defer close(doneCh)
		defer cancel()
		w.run(workerCtx)
	}()
}

// stop cancels the worker and waits for it to exit within ctx. If ctx expires
// first, stopping remains true so no new worker can start while the in-flight
// goroutine still owns its resources.
func (w *recallWorker) stop(ctx context.Context) error {
	w.mu.Lock()
	w.stopping = true
	cancel := w.cancel
	doneCh := w.doneCh
	started := w.started
	w.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if !started || doneCh == nil {
		return nil
	}

	select {
	case <-doneCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *recallWorker) run(ctx context.Context) {
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()

	for {
		w.drainOnce(ctx)

		select {
		case <-ctx.Done():
			return
		case <-w.wakeCh:
		case <-ticker.C:
		}
	}
}

func (w *recallWorker) drainOnce(ctx context.Context) {
	outbox, ok := w.r.sessionStore.(session.RecallOutboxStore)
	if !ok || ctx.Err() != nil {
		return
	}
	scopeKeys := w.activeScopeKeys()
	if len(scopeKeys) == 0 {
		return
	}
	for _, scopeKey := range scopeKeys {
		if ctx.Err() != nil {
			return
		}
		for {
			if ctx.Err() != nil {
				return
			}
			jobs, err := outbox.ClaimRecallJobs(ctx, session.RecallClaimOptions{
				ScopeKey:      scopeKey,
				WorkerID:      w.workerID,
				LeaseDuration: w.leaseDuration,
				Limit:         w.claimLimit,
				Now:           time.Now().UTC(),
			})
			if err != nil {
				if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
					slog.WarnContext(ctx, "Recall worker failed to claim jobs", "scope_key", scopeKey, "error", sanitizeRecallError(err))
				}
				break
			}
			if len(jobs) == 0 {
				break
			}
			for _, job := range jobs {
				if ctx.Err() != nil {
					return
				}
				w.processJob(ctx, outbox, job)
			}
			if len(jobs) < w.claimLimit {
				break
			}
		}
	}
}

func (w *recallWorker) activeScopeKeys() []string {
	tm := w.r.team
	if w.r.teamEnvironments != nil {
		if lease, err := w.r.teamEnvironments.AcquireCurrent(); err == nil {
			tm = lease.Environment().Team()
			defer func() { _ = lease.Release(context.Background()) }()
		}
	}
	if tm == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var keys []string
	for _, name := range tm.AgentNames() {
		a, err := tm.Agent(name)
		if err != nil || a == nil {
			continue
		}
		rc := a.Recall()
		if rc == nil || rc.Store == nil {
			continue
		}
		key := strings.TrimSpace(recallPolicyID(a))
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	return keys
}

func (w *recallWorker) acquireStoreForScopeKey(ctx context.Context, scopeKey string) (memory.Store, func()) {
	release := func() {}
	tm := w.r.team
	if w.r.teamEnvironments != nil {
		if lease, err := w.r.teamEnvironments.AcquireCurrent(); err == nil {
			tm = lease.Environment().Team()
			release = func() { _ = lease.Release(context.WithoutCancel(ctx)) }
		}
	}
	if tm == nil {
		release()
		return nil, func() {}
	}
	for _, name := range tm.AgentNames() {
		a, err := tm.Agent(name)
		if err != nil || a == nil {
			continue
		}
		rc := a.Recall()
		if rc == nil || rc.Store == nil {
			continue
		}
		if recallPolicyID(a) == scopeKey {
			return rc.Store, release
		}
	}
	release()
	return nil, func() {}
}

func (w *recallWorker) retryBackoff(attempts int) time.Duration {
	if attempts <= 1 {
		return w.baseBackoff
	}
	shift := min(attempts-1, 10)
	d := w.baseBackoff << shift
	if d > w.maxBackoff || d <= 0 {
		return w.maxBackoff
	}
	return d
}

func (w *recallWorker) processJob(ctx context.Context, outbox session.RecallOutboxStore, job session.RecallJob) {
	w.inFlight.Add(1)
	defer w.inFlight.Add(-1)

	attemptCtx, cancel := context.WithTimeout(ctx, w.attemptTimeout)
	defer cancel()

	var err error
	switch job.Kind {
	case session.RecallJobKindDelete:
		err = w.processDeleteJob(attemptCtx, job)
	case session.RecallJobKindRemove:
		err = w.processRemoveJob(attemptCtx, outbox, job)
	case session.RecallJobKindIndex, session.RecallJobKindEdit:
		err = w.processIndexJob(attemptCtx, outbox, job)
	default:
		slog.WarnContext(attemptCtx, "Recall worker dropping unknown job kind", "job_id", job.JobID, "kind", job.Kind)
		_ = outbox.AckRecallJob(context.WithoutCancel(ctx), job.JobID, job.LeaseToken, time.Now().UTC())
		return
	}

	if err == nil {
		if ackErr := outbox.AckRecallJob(context.WithoutCancel(ctx), job.JobID, job.LeaseToken, time.Now().UTC()); ackErr != nil && !errors.Is(ackErr, session.ErrRecallLeaseMismatch) {
			slog.WarnContext(attemptCtx, "Recall worker failed to ack job", "job_id", job.JobID, "error", sanitizeRecallError(ackErr))
		}
		return
	}

	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		// Runtime is shutting down; leave lease to expire cleanly.
		return
	}
	if errors.Is(err, session.ErrRecallLeaseMismatch) {
		return
	}

	maxAttempts := job.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = w.maxAttempts
	}
	retryErr := outbox.RetryRecallJob(context.WithoutCancel(ctx), job.JobID, job.LeaseToken, session.RecallRetryOptions{
		Backoff:     w.retryBackoff(job.Attempts),
		LastError:   sanitizeRecallError(err),
		MaxAttempts: maxAttempts,
		Now:         time.Now().UTC(),
	})
	if retryErr != nil && !errors.Is(retryErr, session.ErrRecallLeaseMismatch) {
		slog.WarnContext(attemptCtx, "Recall worker failed to schedule retry", "job_id", job.JobID, "error", sanitizeRecallError(retryErr))
	}
}

func (w *recallWorker) processDeleteJob(ctx context.Context, job session.RecallJob) error {
	var meta recallJobMetadata
	if strings.TrimSpace(job.MetadataJSON) != "" {
		if err := json.Unmarshal([]byte(job.MetadataJSON), &meta); err != nil {
			slog.WarnContext(ctx, "Recall delete job has invalid metadata; dropping", "job_id", job.JobID)
			return nil
		}
	}
	scope := strings.TrimSpace(meta.Scope)
	if scope == "" || strings.TrimSpace(job.SessionID) == "" {
		slog.WarnContext(ctx, "Recall delete job missing scope or session_id; dropping", "job_id", job.JobID)
		return nil
	}
	if meta.PolicyID != "" && meta.PolicyID != job.ScopeKey {
		slog.WarnContext(ctx, "Recall delete job policy mismatch; dropping", "job_id", job.JobID)
		return nil
	}
	store, release := w.acquireStoreForScopeKey(ctx, job.ScopeKey)
	if store == nil {
		return errors.New("recall store unavailable for delete job scope key")
	}
	defer release()
	return store.ForgetChat(ctx, scope, job.SessionID)
}

// processRemoveJob deletes specific edited-to-private chat rows without
// running extraction or purging the whole thread.
func (w *recallWorker) processRemoveJob(ctx context.Context, outbox session.RecallOutboxStore, job session.RecallJob) error {
	var meta recallJobMetadata
	if strings.TrimSpace(job.MetadataJSON) != "" {
		if err := json.Unmarshal([]byte(job.MetadataJSON), &meta); err != nil {
			slog.WarnContext(ctx, "Recall remove job has invalid metadata; dropping", "job_id", job.JobID)
			return nil
		}
	}
	scope := strings.TrimSpace(meta.Scope)
	if scope == "" || strings.TrimSpace(job.SessionID) == "" || len(job.SourceRefs) == 0 {
		return nil
	}
	if meta.PolicyID != "" && meta.PolicyID != job.ScopeKey {
		return nil
	}
	store, release := w.acquireStoreForScopeKey(ctx, job.ScopeKey)
	if store == nil {
		return errors.New("recall store unavailable for remove job scope key")
	}
	defer release()

	// If the row was subsequently edited back to a visible public revision,
	// skip deleting it.
	if validator, ok := w.r.sessionStore.(recallSourceValidator); ok {
		for _, ref := range job.SourceRefs {
			if ref.MessageID <= 0 {
				continue
			}
			// Only delete if the row is not currently visible at a newer revision.
			if sources, err := outbox.ReadRecallSources(ctx, session.RecallJob{
				RecallWorkDescriptor: session.RecallWorkDescriptor{
					SessionID:  job.SessionID,
					SourceRefs: []session.RecallSourceRef{ref},
				},
			}); err == nil && len(sources) > 0 && filterRecallText(sources[0].Text) != "" {
				if valid, vErr := validator.ValidateRecallSource(ctx, ref); vErr == nil && valid {
					continue
				}
			}
			msgIDStr := strconv.FormatInt(ref.MessageID, 10)
			if err := store.DeleteChat(ctx, scope, job.SessionID, msgIDStr); err != nil && !errors.Is(err, memory.ErrNotFound) {
				return err
			}
		}
		return nil
	}

	for _, ref := range job.SourceRefs {
		if ref.MessageID <= 0 {
			continue
		}
		msgIDStr := strconv.FormatInt(ref.MessageID, 10)
		if err := store.DeleteChat(ctx, scope, job.SessionID, msgIDStr); err != nil && !errors.Is(err, memory.ErrNotFound) {
			return err
		}
	}
	return nil
}

func (w *recallWorker) processIndexJob(ctx context.Context, outbox session.RecallOutboxStore, job session.RecallJob) error {
	var meta recallJobMetadata
	if strings.TrimSpace(job.MetadataJSON) != "" {
		if err := json.Unmarshal([]byte(job.MetadataJSON), &meta); err != nil {
			slog.WarnContext(ctx, "Recall index job has invalid metadata; dropping", "job_id", job.JobID)
			return nil
		}
	}

	sessMeta, err := session.ReadSessionMetadata(ctx, w.r.sessionStore, job.SessionID)
	if errors.Is(err, session.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if sessMeta == nil {
		return nil
	}
	sess := sessMeta
	// A job can be recovered before any resident driver attaches to this session.
	// Resolve its recorded immutable revision, never whatever environment happens
	// to be active on a later turn. Hold the lease across model and storage calls.
	opCtx := ctx
	if meta.EnvironmentRevision != "" {
		if w.r.teamEnvironments == nil {
			return nil
		}
		lease, leaseErr := w.r.teamEnvironments.Acquire(meta.EnvironmentRevision)
		if leaseErr != nil {
			return leaseErr
		}
		defer func() { _ = lease.Release(context.WithoutCancel(ctx)) }()
		opCtx = environmentScopedContext(ctx, lease)
	} else if w.r.teamEnvironments != nil {
		return nil
	}

	agentName := strings.TrimSpace(meta.AgentName)
	if agentName == "" {
		agentName = sess.AgentName
	}
	tm := w.r.teamForContext(opCtx, sess)
	if tm == nil {
		return errors.New("team unavailable for recall index job")
	}
	a, err := tm.Agent(agentName)
	if err != nil || a == nil {
		slog.WarnContext(opCtx, "Recall index job agent not found; dropping", "job_id", job.JobID, "agent", agentName)
		return nil
	}

	recall := a.Recall()
	if recall == nil || recall.Store == nil {
		return nil
	}
	if recallPolicyID(a) != job.ScopeKey {
		slog.WarnContext(opCtx, "Recall index job policy mismatch; dropping", "job_id", job.JobID)
		return nil
	}

	scope := strings.TrimSpace(recallScope(sess, a))
	if scope == "" {
		return nil
	}
	if meta.Scope != "" && meta.Scope != scope {
		slog.WarnContext(opCtx, "Recall index job scope mismatch; dropping", "job_id", job.JobID)
		return nil
	}
	factScope := strings.TrimSpace(recallFactScope(sess, a))

	validation, err := outbox.RevalidateRecallJob(opCtx, job)
	if err != nil {
		return err
	}
	if !validation.Valid {
		return nil
	}

	sources, err := outbox.ReadRecallSources(opCtx, job)
	if err != nil {
		return err
	}
	if len(sources) == 0 {
		return nil
	}

	sourceHashByID := make(map[int64]struct {
		hash string
		rev  int64
	}, len(job.SourceRefs))
	for _, ref := range job.SourceRefs {
		sourceHashByID[ref.MessageID] = struct {
			hash string
			rev  int64
		}{hash: ref.ContentHash, rev: ref.Revision}
	}

	isEdit := job.Kind == session.RecallJobKindEdit || meta.Outcome == "edit"
	var chatRecordIDs []string
	var factRecordIDs []string
	var promptMsgs []recallPromptMessage
	var hasTaskInput bool

	for _, src := range sources {
		msgIDStr := strconv.FormatInt(src.MessageID, 10)
		filtered := filterRecallText(src.Text)
		if filtered == "" {
			if isEdit && meta.Index && recall.IndexChatHistory {
				if err := recall.Store.DeleteChat(opCtx, scope, job.SessionID, msgIDStr); err != nil && !errors.Is(err, memory.ErrNotFound) {
					return err
				}
			}
			continue
		}
		if src.Role == "user" || src.Role == "agent" {
			hasTaskInput = true
		}
		promptMsgs = append(promptMsgs, recallPromptMessage{
			Role: src.Role,
			Text: filtered,
		})

		if meta.Index && recall.IndexChatHistory {
			refInfo := sourceHashByID[src.MessageID]
			chatMsg := memory.ChatMessage{
				Scope:     scope,
				ThreadID:  job.SessionID,
				MessageID: msgIDStr,
				Role:      src.Role,
				Content:   filtered,
				Metadata: map[string]string{
					"scope":       scope,
					"session_id":  job.SessionID,
					"agent_name":  a.Name(),
					"policy_id":   job.ScopeKey,
					"source_hash": refInfo.hash,
				},
				Revision: refInfo.rev,
			}
			if isEdit {
				if err := recall.Store.EditChat(opCtx, chatMsg); err != nil {
					return err
				}
			} else {
				if err := recall.Store.UpsertChat(opCtx, chatMsg); err != nil {
					return err
				}
			}
			chatRecordIDs = append(chatRecordIDs, memory.ChatRecordID(scope, job.SessionID, msgIDStr))
		}
	}

	// An edit or filtering can leave only assistant rows in a previously eligible job.
	if !isEdit && meta.Extract && hasTaskInput && recall.ExtractionModel != nil && factScope != "" {
		existing, err := recall.Store.ListFacts(opCtx, factScope, memory.ListFactsOptions{
			Limit: recallMaxExistingFacts,
		})
		if err != nil {
			return err
		}
		changes, err := w.r.extractRecallFacts(opCtx, sess, a, recall.ExtractionModel, existing, promptMsgs)
		if err != nil {
			return err
		}

		// Revalidate lease and source after the potentially long model call
		// before mutating durable memory facts.
		if err := outbox.RenewRecallLease(opCtx, job.JobID, job.LeaseToken, w.leaseDuration, time.Now().UTC()); err != nil {
			return err
		}
		reval, err := outbox.RevalidateRecallJob(opCtx, job)
		if err != nil {
			return err
		}
		if !reval.Valid {
			return nil
		}

		if err := recall.Store.ApplyFacts(opCtx, factScope, job.JobID, changes); err != nil {
			return err
		}
		for _, ch := range changes {
			if ch.Op.EffectiveOp() == memory.FactOpUpsert {
				factRecordIDs = append(factRecordIDs, memory.FactRecordID(factScope, ch.Key))
			}
		}
	}

	if recall.EmbeddingModel != nil && (len(chatRecordIDs) > 0 || len(factRecordIDs) > 0) {
		modelSpace := recallEmbeddingModelSpace(recall.EmbeddingModel)
		if modelSpace != "" {
			var pending []memory.EmbeddingTarget
			if len(chatRecordIDs) > 0 {
				chatPending, err := recall.Store.ListPendingEmbeddingsFor(opCtx, scope, modelSpace, chatRecordIDs)
				if err != nil {
					return err
				}
				pending = append(pending, chatPending...)
			}
			if len(factRecordIDs) > 0 && factScope != "" {
				factPending, err := recall.Store.ListPendingEmbeddingsFor(opCtx, factScope, modelSpace, factRecordIDs)
				if err != nil {
					return err
				}
				pending = append(pending, factPending...)
			}
			if len(pending) > 0 {
				updates := make([]memory.VectorUpdate, 0, len(pending))
				for _, target := range pending {
					vec, embedErr := w.r.embedRecallText(opCtx, sess, a, recall.EmbeddingModel, target.Content)
					if embedErr != nil {
						return embedErr
					}
					updates = append(updates, memory.VectorUpdate{
						RecordID:   target.RecordID,
						ModelSpace: modelSpace,
						Values:     vec,
						Revision:   target.Revision,
					})
				}
				if len(updates) > 0 {
					if err := recall.Store.UpsertVectors(opCtx, updates); err != nil {
						return err
					}
				}
			}
		}
	}

	return nil
}
