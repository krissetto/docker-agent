package session

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

var _ RecallOutboxStore = (*InMemorySessionStore)(nil)

// SettleSessionWithRecall atomically commits the session metadata snapshot
// (preserving existing messages and row IDs, and rejecting origin changes) and
// enqueues unique recall work descriptors under coordinationMu.
func (s *InMemorySessionStore) SettleSessionWithRecall(ctx context.Context, sess *Session, jobs []RecallWorkDescriptor) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if sess == nil || sess.ID == "" {
		return ErrEmptyID
	}
	for _, job := range jobs {
		if err := validateRecallDescriptor(job); err != nil {
			return err
		}
	}

	s.coordinationMu.Lock()
	defer s.coordinationMu.Unlock()

	newSession := sess.OwnSnapshot()
	newSession.Messages = nil
	if existing, exists := s.sessions.Load(sess.ID); exists {
		existing.mu.RLock()
		if existing.Origin != newSession.Origin {
			existing.mu.RUnlock()
			return fmt.Errorf("settle session %q: %w", sess.ID, ErrOriginMismatch)
		}
		newSession.Messages = make([]Item, len(existing.Messages))
		copy(newSession.Messages, existing.Messages)
		existing.mu.RUnlock()
	}
	s.sessions.Store(sess.ID, newSession)

	s.enqueueRecallJobsLocked(jobs, time.Now().UTC())
	return nil
}

// EnqueueRecallJobs idempotently inserts one or more unique recall work descriptors.
func (s *InMemorySessionStore) EnqueueRecallJobs(ctx context.Context, jobs []RecallWorkDescriptor) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(jobs) == 0 {
		return nil
	}
	for _, job := range jobs {
		if err := validateRecallDescriptor(job); err != nil {
			return err
		}
	}

	s.coordinationMu.Lock()
	defer s.coordinationMu.Unlock()
	s.enqueueRecallJobsLocked(jobs, time.Now().UTC())
	return nil
}

func (s *InMemorySessionStore) enqueueRecallJobsLocked(jobs []RecallWorkDescriptor, now time.Time) {
	if len(jobs) == 0 {
		return
	}
	if s.recallJobs == nil {
		s.recallJobs = make(map[string]*RecallJob)
	}
	ts := normalizeRecallNow(now)
	for _, desc := range jobs {
		if _, exists := s.recallJobs[desc.JobID]; exists {
			continue
		}
		refs := cloneRecallSourceRefs(desc.SourceRefs)
		for i := range refs {
			if refs[i].SessionID == "" {
				refs[i].SessionID = desc.SessionID
			}
		}
		d := desc
		d.SourceRefs = refs
		s.recallJobs[desc.JobID] = &RecallJob{
			RecallWorkDescriptor: d,
			Status:               RecallJobStatusPending,
			AvailableAt:          ts,
			CreatedAt:            ts,
			UpdatedAt:            ts,
		}
	}
}

// ClaimRecallJobs atomically leases up to opts.Limit eligible jobs for opts.ScopeKey.
func (s *InMemorySessionStore) ClaimRecallJobs(ctx context.Context, opts RecallClaimOptions) ([]RecallJob, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.ScopeKey == "" {
		return nil, ErrRecallEmptyScope
	}
	if opts.WorkerID == "" {
		return nil, fmt.Errorf("%w: worker_id is required", ErrRecallInvalidDescriptor)
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = defaultRecallClaimLimit
	}
	leaseDuration := opts.LeaseDuration
	if leaseDuration <= 0 {
		leaseDuration = defaultRecallLease
	}
	now := normalizeRecallNow(opts.Now)

	s.coordinationMu.Lock()
	defer s.coordinationMu.Unlock()

	// Enforce head-of-line per (scope_key, session_id): only the earliest active
	// (pending or leased) job per session is eligible to be claimed.
	headBySession := make(map[string]*RecallJob)
	for _, job := range s.recallJobs {
		if job.ScopeKey != opts.ScopeKey {
			continue
		}
		if job.Status != RecallJobStatusPending && job.Status != RecallJobStatusLeased {
			continue
		}
		prev, ok := headBySession[job.SessionID]
		if !ok || job.CreatedAt.Before(prev.CreatedAt) || (job.CreatedAt.Equal(prev.CreatedAt) && job.JobID < prev.JobID) {
			headBySession[job.SessionID] = job
		}
	}
	var eligible []*RecallJob
	for _, job := range headBySession {
		if (job.Status == RecallJobStatusPending && !job.AvailableAt.After(now)) ||
			(job.Status == RecallJobStatusLeased && !job.LeaseUntil.IsZero() && !job.LeaseUntil.After(now)) {
			eligible = append(eligible, job)
		}
	}
	if len(eligible) == 0 {
		return nil, nil
	}

	slices.SortFunc(eligible, func(a, b *RecallJob) int {
		if !a.AvailableAt.Equal(b.AvailableAt) {
			if a.AvailableAt.Before(b.AvailableAt) {
				return -1
			}
			return 1
		}
		if !a.CreatedAt.Equal(b.CreatedAt) {
			if a.CreatedAt.Before(b.CreatedAt) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.JobID, b.JobID)
	})

	if len(eligible) > limit {
		eligible = eligible[:limit]
	}

	claimed := make([]RecallJob, 0, len(eligible))
	for _, job := range eligible {
		job.Status = RecallJobStatusLeased
		job.Attempts++
		job.LeaseOwner = opts.WorkerID
		job.LeaseToken = uuid.NewString()
		job.LeaseUntil = now.Add(leaseDuration)
		job.UpdatedAt = now
		claimed = append(claimed, cloneRecallJob(job))
	}
	return claimed, nil
}

// RenewRecallLease extends an active lease when jobID and leaseToken match.
func (s *InMemorySessionStore) RenewRecallLease(ctx context.Context, jobID, leaseToken string, leaseDuration time.Duration, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if jobID == "" || leaseToken == "" {
		return ErrRecallLeaseMismatch
	}
	if leaseDuration <= 0 {
		leaseDuration = defaultRecallLease
	}
	ts := normalizeRecallNow(now)

	s.coordinationMu.Lock()
	defer s.coordinationMu.Unlock()

	job, ok := s.recallJobs[jobID]
	if !ok || job.Status != RecallJobStatusLeased || job.LeaseToken != leaseToken {
		return ErrRecallLeaseMismatch
	}
	job.LeaseUntil = ts.Add(leaseDuration)
	job.UpdatedAt = ts
	return nil
}

// AckRecallJob marks a leased job completed when jobID and leaseToken match.
func (s *InMemorySessionStore) AckRecallJob(ctx context.Context, jobID, leaseToken string, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if jobID == "" || leaseToken == "" {
		return ErrRecallLeaseMismatch
	}
	ts := normalizeRecallNow(now)

	s.coordinationMu.Lock()
	defer s.coordinationMu.Unlock()

	job, ok := s.recallJobs[jobID]
	if !ok || job.Status != RecallJobStatusLeased || job.LeaseToken != leaseToken {
		return ErrRecallLeaseMismatch
	}
	job.Status = RecallJobStatusCompleted
	job.LeaseOwner = ""
	job.LeaseToken = ""
	job.LeaseUntil = time.Time{}
	job.UpdatedAt = ts
	return nil
}

// RetryRecallJob releases a leased job back to pending (with backoff) or
// transitions it to failed when MaxAttempts is reached.
func (s *InMemorySessionStore) RetryRecallJob(ctx context.Context, jobID, leaseToken string, opts RecallRetryOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if jobID == "" || leaseToken == "" {
		return ErrRecallLeaseMismatch
	}
	ts := normalizeRecallNow(opts.Now)

	s.coordinationMu.Lock()
	defer s.coordinationMu.Unlock()

	job, ok := s.recallJobs[jobID]
	if !ok || job.Status != RecallJobStatusLeased || job.LeaseToken != leaseToken {
		return ErrRecallLeaseMismatch
	}
	effectiveMax := opts.MaxAttempts
	if effectiveMax <= 0 {
		effectiveMax = job.MaxAttempts
	}
	job.MaxAttempts = effectiveMax
	job.LeaseOwner = ""
	job.LeaseToken = ""
	job.LeaseUntil = time.Time{}
	job.LastError = opts.LastError
	job.UpdatedAt = ts
	if effectiveMax > 0 && job.Attempts >= effectiveMax {
		job.Status = RecallJobStatusFailed
		job.AvailableAt = ts
	} else {
		job.Status = RecallJobStatusPending
		if opts.Backoff > 0 {
			job.AvailableAt = ts.Add(opts.Backoff)
		} else {
			job.AvailableAt = ts
		}
	}
	return nil
}

// InvalidateRecallForSession invalidates pending/leased index/edit jobs for
// sessionID, creates a unique scoped delete job per prior binding, and
// optionally enqueues an explicit deleteJob.
func (s *InMemorySessionStore) InvalidateRecallForSession(ctx context.Context, sessionID, reason string, deleteJob *RecallWorkDescriptor) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if sessionID == "" {
		return ErrEmptyID
	}
	if deleteJob != nil {
		if err := validateRecallDescriptor(*deleteJob); err != nil {
			return err
		}
	}

	s.coordinationMu.Lock()
	defer s.coordinationMu.Unlock()

	s.invalidateRecallForSessionLocked(sessionID, reason)
	if deleteJob != nil {
		s.enqueueRecallJobsLocked([]RecallWorkDescriptor{*deleteJob}, time.Now().UTC())
	}
	return nil
}

func (s *InMemorySessionStore) invalidateRecallForSessionLocked(sessionID, reason string) {
	if sessionID == "" || len(s.recallJobs) == 0 {
		return
	}
	now := time.Now().UTC()
	type scopeBinding struct {
		scopeKey     string
		metadataJSON string
		updatedAt    time.Time
		jobID        string
	}
	bindings := make(map[string]scopeBinding)
	for _, job := range s.recallJobs {
		if job.SessionID != sessionID || (job.Kind != RecallJobKindIndex && job.Kind != RecallJobKindEdit && job.Kind != RecallJobKindRemove) {
			continue
		}
		prev, ok := bindings[job.ScopeKey]
		if !ok || job.UpdatedAt.After(prev.updatedAt) || (job.UpdatedAt.Equal(prev.updatedAt) && job.JobID > prev.jobID) {
			bindings[job.ScopeKey] = scopeBinding{
				scopeKey:     job.ScopeKey,
				metadataJSON: job.MetadataJSON,
				updatedAt:    job.UpdatedAt,
				jobID:        job.JobID,
			}
		}
		if job.Status == RecallJobStatusPending || job.Status == RecallJobStatusLeased {
			job.Status = RecallJobStatusInvalidated
			job.InvalidReason = reason
			job.LeaseOwner = ""
			job.LeaseToken = ""
			job.LeaseUntil = time.Time{}
			job.UpdatedAt = now
		}
	}
	if len(bindings) == 0 {
		return
	}
	deleteJobs := make([]RecallWorkDescriptor, 0, len(bindings))
	for _, b := range bindings {
		deleteJobs = append(deleteJobs, RecallWorkDescriptor{
			JobID:        recallDeleteJobID(b.scopeKey, sessionID),
			ScopeKey:     b.scopeKey,
			SessionID:    sessionID,
			Kind:         RecallJobKindDelete,
			MetadataJSON: b.metadataJSON,
		})
	}
	s.enqueueRecallJobsLocked(deleteJobs, now)
}

// InvalidateRecallForMessages invalidates only pending/leased index/edit jobs
// referencing any of messageIDs in sessionID.
func (s *InMemorySessionStore) InvalidateRecallForMessages(ctx context.Context, sessionID string, messageIDs []int64, reason string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if sessionID == "" {
		return ErrEmptyID
	}
	if len(messageIDs) == 0 {
		return nil
	}

	s.coordinationMu.Lock()
	defer s.coordinationMu.Unlock()

	for _, msgID := range messageIDs {
		s.invalidateRecallForMessageLocked(sessionID, msgID, nil, reason)
	}
	return nil
}

func (s *InMemorySessionStore) invalidateRecallForMessageLocked(sessionID string, messageID int64, msg *Message, reason string) {
	if sessionID == "" || messageID <= 0 || len(s.recallJobs) == 0 {
		return
	}
	now := time.Now().UTC()
	type priorBinding struct {
		scopeKey     string
		turnID       string
		metadataJSON string
		maxRevision  int64
		updatedAt    time.Time
		jobID        string
	}
	byScope := make(map[string]priorBinding)
	var followUpJobs []RecallWorkDescriptor
	for _, job := range s.recallJobs {
		if job.Kind != RecallJobKindIndex && job.Kind != RecallJobKindEdit && job.Kind != RecallJobKindRemove {
			continue
		}
		var matched bool
		var refRev int64
		var remaining []RecallSourceRef
		for _, ref := range job.SourceRefs {
			refSessionID := ref.SessionID
			if refSessionID == "" {
				refSessionID = job.SessionID
			}
			if refSessionID == sessionID && ref.MessageID == messageID {
				matched = true
				refRev = ref.Revision
			} else {
				remaining = append(remaining, ref)
			}
		}
		if !matched {
			continue
		}
		prev, ok := byScope[job.ScopeKey]
		if !ok || refRev > prev.maxRevision ||
			(refRev == prev.maxRevision && (job.UpdatedAt.After(prev.updatedAt) || (job.UpdatedAt.Equal(prev.updatedAt) && job.JobID > prev.jobID))) {
			byScope[job.ScopeKey] = priorBinding{
				scopeKey:     job.ScopeKey,
				turnID:       job.TurnID,
				metadataJSON: job.MetadataJSON,
				maxRevision:  refRev,
				updatedAt:    job.UpdatedAt,
				jobID:        job.JobID,
			}
		}
		if job.Status == RecallJobStatusPending || job.Status == RecallJobStatusLeased {
			if job.Kind == RecallJobKindIndex && len(remaining) > 0 {
				followUpJobs = append(followUpJobs, RecallWorkDescriptor{
					JobID:        recallRemainingIndexJobID(job.JobID, messageID),
					ScopeKey:     job.ScopeKey,
					SessionID:    job.SessionID,
					Kind:         RecallJobKindIndex,
					TurnID:       job.TurnID,
					MetadataJSON: job.MetadataJSON,
					SourceRefs:   remaining,
				})
			}
			job.Status = RecallJobStatusInvalidated
			job.InvalidReason = reason
			job.LeaseOwner = ""
			job.LeaseToken = ""
			job.LeaseUntil = time.Time{}
			job.UpdatedAt = now
		}
	}
	if len(byScope) == 0 {
		return
	}
	if msg != nil {
		newHash := s.recallChildLocked(sessionID, msg).RecallMessageContentHash(msg)
		for _, b := range byScope {
			nextRev := b.maxRevision + 1
			if newHash != "" {
				followUpJobs = append(followUpJobs, RecallWorkDescriptor{
					JobID:        recallEditJobID(b.scopeKey, sessionID, messageID, newHash, nextRev),
					ScopeKey:     b.scopeKey,
					SessionID:    sessionID,
					Kind:         RecallJobKindEdit,
					TurnID:       b.turnID,
					MetadataJSON: b.metadataJSON,
					SourceRefs: []RecallSourceRef{{
						SessionID:   sessionID,
						MessageID:   messageID,
						ContentHash: newHash,
						Revision:    nextRev,
					}},
				})
			} else {
				followUpJobs = append(followUpJobs, RecallWorkDescriptor{
					JobID:        recallRemoveJobID(b.scopeKey, sessionID, messageID, nextRev),
					ScopeKey:     b.scopeKey,
					SessionID:    sessionID,
					Kind:         RecallJobKindRemove,
					TurnID:       b.turnID,
					MetadataJSON: b.metadataJSON,
					SourceRefs: []RecallSourceRef{{
						SessionID: sessionID,
						MessageID: messageID,
						Revision:  nextRev,
					}},
				})
			}
		}
	}
	s.enqueueRecallJobsLocked(followUpJobs, now)
}

// ValidateRecallSource checks whether a single source reference still exists,
// is non-pending, is recall-projectable, and matches its recorded ContentHash.
func (s *InMemorySessionStore) ValidateRecallSource(ctx context.Context, ref RecallSourceRef) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if ref.SessionID == "" || ref.MessageID <= 0 || ref.ContentHash == "" {
		return false, nil
	}
	msg, child := s.loadRecallMessageInMemory(ref.SessionID, ref.MessageID)
	if msg == nil || msg.Pending {
		return false, nil
	}
	hash := child.RecallMessageContentHash(msg)
	if hash == "" {
		return false, nil
	}
	if hash != ref.ContentHash {
		return false, nil
	}
	return true, nil
}

// RevalidateRecallJob checks all SourceRefs of job against current in-memory
// session state.
func (s *InMemorySessionStore) RevalidateRecallJob(ctx context.Context, job RecallJob) (RecallSourceValidation, error) {
	if err := ctx.Err(); err != nil {
		return RecallSourceValidation{}, err
	}
	var res RecallSourceValidation
	for _, ref := range job.SourceRefs {
		if (ref.SessionID != "" && ref.SessionID != job.SessionID) || ref.ContentHash == "" {
			res.ChangedIDs = append(res.ChangedIDs, ref.MessageID)
			continue
		}
		msg, child := s.loadRecallMessageInMemory(job.SessionID, ref.MessageID)
		if msg == nil {
			res.MissingIDs = append(res.MissingIDs, ref.MessageID)
			continue
		}
		if msg.Pending {
			res.PendingIDs = append(res.PendingIDs, ref.MessageID)
			continue
		}
		hash := child.RecallMessageContentHash(msg)
		if hash == "" || hash != ref.ContentHash {
			res.ChangedIDs = append(res.ChangedIDs, ref.MessageID)
		}
	}
	res.Valid = len(res.MissingIDs) == 0 && len(res.ChangedIDs) == 0 && len(res.PendingIDs) == 0
	if !res.Valid {
		var reasons []string
		if len(res.MissingIDs) > 0 {
			reasons = append(reasons, "missing_sources")
		}
		if len(res.PendingIDs) > 0 {
			reasons = append(reasons, "pending_sources")
		}
		if len(res.ChangedIDs) > 0 {
			reasons = append(reasons, "changed_sources")
		}
		res.InvalidReason = strings.Join(reasons, ",")
	}
	return res, nil
}

// ReadRecallSources performs a detached, projection- and hash-checked load of
// the messages referenced by job.
func (s *InMemorySessionStore) ReadRecallSources(ctx context.Context, job RecallJob) ([]RecallMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([]RecallMessage, 0, len(job.SourceRefs))
	for _, ref := range job.SourceRefs {
		if ref.SessionID != "" && ref.SessionID != job.SessionID {
			return nil, fmt.Errorf("%w: message %d references foreign session %q", ErrRecallSourceStale, ref.MessageID, ref.SessionID)
		}
		if ref.ContentHash == "" {
			return nil, fmt.Errorf("%w: message %d missing content hash", ErrRecallSourceStale, ref.MessageID)
		}
		msg, child := s.loadRecallMessageInMemory(job.SessionID, ref.MessageID)
		if msg == nil {
			return nil, fmt.Errorf("%w: message %d missing", ErrRecallSourceStale, ref.MessageID)
		}
		if msg.Pending {
			return nil, fmt.Errorf("%w: message %d is pending", ErrRecallSourceStale, ref.MessageID)
		}
		role, text := child.RecallProjectMessage(msg)
		hash := child.RecallMessageContentHash(msg)
		if role == "" || text == "" || hash == "" {
			return nil, fmt.Errorf("%w: message %d is not recall-projectable", ErrRecallSourceStale, ref.MessageID)
		}
		if hash != ref.ContentHash {
			return nil, fmt.Errorf("%w: message %d content hash mismatch", ErrRecallSourceStale, ref.MessageID)
		}
		out = append(out, RecallMessage{
			MessageID: ref.MessageID,
			Role:      role,
			Text:      text,
			AgentName: msg.AgentName,
		})
	}
	return out, nil
}

// ListRecallJobs lists recall outbox jobs filtered by optional scopeKey,
// sessionID, and status.
func (s *InMemorySessionStore) ListRecallJobs(ctx context.Context, scopeKey, sessionID string, status RecallJobStatus) ([]RecallJob, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.coordinationMu.Lock()
	defer s.coordinationMu.Unlock()

	var out []RecallJob
	for _, job := range s.recallJobs {
		if scopeKey != "" && job.ScopeKey != scopeKey {
			continue
		}
		if sessionID != "" && job.SessionID != sessionID {
			continue
		}
		if status != "" && job.Status != status {
			continue
		}
		out = append(out, cloneRecallJob(job))
	}
	slices.SortFunc(out, func(a, b RecallJob) int {
		if !a.CreatedAt.Equal(b.CreatedAt) {
			if a.CreatedAt.Before(b.CreatedAt) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.JobID, b.JobID)
	})
	return out, nil
}

func (s *InMemorySessionStore) loadRecallMessageInMemory(sessionID string, messageID int64) (*Message, ChildRecord) {
	s.coordinationMu.Lock()
	defer s.coordinationMu.Unlock()
	sess, ok := s.sessions.Load(sessionID)
	if !ok {
		return nil, ChildRecord{}
	}
	sess.mu.RLock()
	defer sess.mu.RUnlock()
	for _, item := range sess.Messages {
		if item.Message != nil && item.Message.ID == messageID {
			cp := *item.Message
			cp.Message = cloneChatMessage(item.Message.Message)
			return &cp, s.recallChildLocked(sessionID, &cp)
		}
	}
	return nil, ChildRecord{}
}

// The caller holds coordinationMu and the message's session lock.
func (s *InMemorySessionStore) recallChildLocked(id string, msg *Message) ChildRecord {
	if msg.InputOrigin == InputOriginAgent {
		sess, ok := s.sessions.Load(id)
		child := s.children[id]
		if ok && sess.AsyncSubagent && child.Node.SessionID == id && child.ParentSessionID == sess.ParentID {
			return child
		}
	}
	return ChildRecord{}
}
