package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

var _ RecallOutboxStore = (*SQLiteSessionStore)(nil)

// SettleSessionWithRecall atomically commits the session metadata snapshot and
// enqueues unique recall work descriptors in a single SQLite write transaction.
func (s *SQLiteSessionStore) SettleSessionWithRecall(ctx context.Context, sess *Session, jobs []RecallWorkDescriptor) error {
	if sess == nil || sess.ID == "" {
		return ErrEmptyID
	}
	for _, job := range jobs {
		if err := validateRecallDescriptor(job); err != nil {
			return err
		}
	}

	tx, err := beginSQLiteWrite(ctx, s.db)
	if err != nil {
		return classifySQLiteContextError(ctx, err)
	}
	defer func() { _ = tx.Rollback() }()

	var existingOrigin string
	err = tx.QueryRowContext(ctx, `SELECT origin FROM sessions WHERE id = ?`, sess.ID).Scan(&existingOrigin)
	if err == nil && existingOrigin != sess.Origin {
		return fmt.Errorf("settle session %q: %w", sess.ID, ErrOriginMismatch)
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return classifySQLiteContextError(ctx, err)
	}

	commitSync, err := s.upsertSessionRowTx(ctx, tx, sess)
	if err != nil {
		return err
	}

	if err := s.enqueueRecallJobsTx(ctx, tx, jobs, time.Now().UTC()); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return classifySQLiteContextError(ctx, err)
	}
	if commitSync != nil {
		commitSync()
	}
	return nil
}

// EnqueueRecallJobs idempotently inserts one or more unique recall work descriptors.
func (s *SQLiteSessionStore) EnqueueRecallJobs(ctx context.Context, jobs []RecallWorkDescriptor) error {
	if len(jobs) == 0 {
		return nil
	}
	for _, job := range jobs {
		if err := validateRecallDescriptor(job); err != nil {
			return err
		}
	}

	tx, err := beginSQLiteWrite(ctx, s.db)
	if err != nil {
		return classifySQLiteContextError(ctx, err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.enqueueRecallJobsTx(ctx, tx, jobs, time.Now().UTC()); err != nil {
		return err
	}
	return classifySQLiteContextError(ctx, tx.Commit())
}

func (s *SQLiteSessionStore) enqueueRecallJobsTx(ctx context.Context, tx *sql.Tx, jobs []RecallWorkDescriptor, now time.Time) error {
	if len(jobs) == 0 {
		return nil
	}
	nowStr := formatRecallTime(normalizeRecallNow(now))
	for _, job := range jobs {
		res, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO recall_outbox_jobs (
				job_id, scope_key, session_id, kind, turn_id, metadata_json,
				status, attempts, max_attempts, lease_owner, lease_token, lease_until,
				available_at, last_error, invalid_reason, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, 0, 0, '', '', '', ?, '', '', ?, ?)`,
			job.JobID, job.ScopeKey, job.SessionID, string(job.Kind), job.TurnID, job.MetadataJSON,
			string(RecallJobStatusPending), nowStr, nowStr, nowStr,
		)
		if err != nil {
			return classifySQLiteContextError(ctx, err)
		}
		inserted, err := res.RowsAffected()
		if err != nil {
			return classifySQLiteContextError(ctx, err)
		}
		if inserted == 0 {
			continue
		}
		for _, ref := range job.SourceRefs {
			refSessionID := ref.SessionID
			if refSessionID == "" {
				refSessionID = job.SessionID
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT OR IGNORE INTO recall_outbox_refs (job_id, session_id, message_id, content_hash, revision)
				 VALUES (?, ?, ?, ?, ?)`,
				job.JobID, refSessionID, ref.MessageID, ref.ContentHash, ref.Revision,
			); err != nil {
				return classifySQLiteContextError(ctx, err)
			}
		}
	}
	return nil
}

// ClaimRecallJobs atomically leases up to opts.Limit eligible jobs for opts.ScopeKey.
// Workers never claim jobs belonging to another runtime/team config scope.
func (s *SQLiteSessionStore) ClaimRecallJobs(ctx context.Context, opts RecallClaimOptions) ([]RecallJob, error) {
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
	nowStr := formatRecallTime(now)
	leaseUntilStr := formatRecallTime(now.Add(leaseDuration))

	tx, err := beginSQLiteWrite(ctx, s.db)
	if err != nil {
		return nil, classifySQLiteContextError(ctx, err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx,
		`WITH ranked AS (
			SELECT job_id, status, available_at, lease_until, created_at,
			       ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY created_at ASC, job_id ASC) AS rn
			FROM recall_outbox_jobs
			WHERE scope_key = ? AND status IN (?, ?)
		)
		SELECT job_id FROM ranked
		WHERE rn = 1
		  AND ((status = ? AND available_at <= ?) OR (status = ? AND lease_until != '' AND lease_until <= ?))
		ORDER BY available_at ASC, created_at ASC, job_id ASC
		LIMIT ?`,
		opts.ScopeKey, string(RecallJobStatusPending), string(RecallJobStatusLeased),
		string(RecallJobStatusPending), nowStr, string(RecallJobStatusLeased), nowStr, limit,
	)
	if err != nil {
		return nil, classifySQLiteContextError(ctx, err)
	}
	defer rows.Close()
	var jobIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, classifySQLiteContextError(ctx, err)
		}
		jobIDs = append(jobIDs, id)
	}
	if err := rows.Close(); err != nil {
		return nil, classifySQLiteContextError(ctx, err)
	}
	if err := rows.Err(); err != nil {
		return nil, classifySQLiteContextError(ctx, err)
	}

	if len(jobIDs) == 0 {
		if err := tx.Commit(); err != nil {
			return nil, classifySQLiteContextError(ctx, err)
		}
		return nil, nil
	}

	claimed := make([]RecallJob, 0, len(jobIDs))
	for _, jobID := range jobIDs {
		token := uuid.NewString()
		if _, err := tx.ExecContext(ctx,
			`UPDATE recall_outbox_jobs
			 SET status = ?, attempts = attempts + 1, lease_owner = ?, lease_token = ?, lease_until = ?, updated_at = ?
			 WHERE job_id = ?`,
			string(RecallJobStatusLeased), opts.WorkerID, token, leaseUntilStr, nowStr, jobID,
		); err != nil {
			return nil, classifySQLiteContextError(ctx, err)
		}
		job, err := s.loadRecallJobTx(ctx, tx, jobID)
		if err != nil {
			return nil, err
		}
		claimed = append(claimed, job)
	}

	if err := tx.Commit(); err != nil {
		return nil, classifySQLiteContextError(ctx, err)
	}
	return claimed, nil
}

// RenewRecallLease extends an active lease when jobID and leaseToken match.
func (s *SQLiteSessionStore) RenewRecallLease(ctx context.Context, jobID, leaseToken string, leaseDuration time.Duration, now time.Time) error {
	if jobID == "" || leaseToken == "" {
		return ErrRecallLeaseMismatch
	}
	if leaseDuration <= 0 {
		leaseDuration = defaultRecallLease
	}
	ts := normalizeRecallNow(now)
	res, err := execSQLiteWrite(ctx, s.db,
		`UPDATE recall_outbox_jobs
		 SET lease_until = ?, updated_at = ?
		 WHERE job_id = ? AND status = ? AND lease_token = ?`,
		formatRecallTime(ts.Add(leaseDuration)), formatRecallTime(ts),
		jobID, string(RecallJobStatusLeased), leaseToken,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return classifySQLiteContextError(ctx, err)
	}
	if n == 0 {
		return ErrRecallLeaseMismatch
	}
	return nil
}

// AckRecallJob marks a leased job completed when jobID and leaseToken match.
func (s *SQLiteSessionStore) AckRecallJob(ctx context.Context, jobID, leaseToken string, now time.Time) error {
	if jobID == "" || leaseToken == "" {
		return ErrRecallLeaseMismatch
	}
	ts := normalizeRecallNow(now)
	res, err := execSQLiteWrite(ctx, s.db,
		`UPDATE recall_outbox_jobs
		 SET status = ?, lease_owner = '', lease_token = '', lease_until = '', updated_at = ?
		 WHERE job_id = ? AND status = ? AND lease_token = ?`,
		string(RecallJobStatusCompleted), formatRecallTime(ts),
		jobID, string(RecallJobStatusLeased), leaseToken,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return classifySQLiteContextError(ctx, err)
	}
	if n == 0 {
		return ErrRecallLeaseMismatch
	}
	return nil
}

// RetryRecallJob releases a leased job back to pending (with backoff) or
// transitions it to failed when MaxAttempts is reached.
func (s *SQLiteSessionStore) RetryRecallJob(ctx context.Context, jobID, leaseToken string, opts RecallRetryOptions) error {
	if jobID == "" || leaseToken == "" {
		return ErrRecallLeaseMismatch
	}
	ts := normalizeRecallNow(opts.Now)
	nowStr := formatRecallTime(ts)

	tx, err := beginSQLiteWrite(ctx, s.db)
	if err != nil {
		return classifySQLiteContextError(ctx, err)
	}
	defer func() { _ = tx.Rollback() }()

	var attempts, maxAttempts int
	err = tx.QueryRowContext(ctx,
		`SELECT attempts, max_attempts FROM recall_outbox_jobs
		 WHERE job_id = ? AND status = ? AND lease_token = ?`,
		jobID, string(RecallJobStatusLeased), leaseToken,
	).Scan(&attempts, &maxAttempts)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRecallLeaseMismatch
	}
	if err != nil {
		return classifySQLiteContextError(ctx, err)
	}

	effectiveMax := opts.MaxAttempts
	if effectiveMax <= 0 {
		effectiveMax = maxAttempts
	}
	nextStatus := RecallJobStatusPending
	availableAt := ts
	if opts.Backoff > 0 {
		availableAt = ts.Add(opts.Backoff)
	}
	if effectiveMax > 0 && attempts >= effectiveMax {
		nextStatus = RecallJobStatusFailed
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE recall_outbox_jobs
		 SET status = ?, max_attempts = ?, lease_owner = '', lease_token = '', lease_until = '',
		     available_at = ?, last_error = ?, updated_at = ?
		 WHERE job_id = ? AND status = ? AND lease_token = ?`,
		string(nextStatus), effectiveMax, formatRecallTime(availableAt), opts.LastError, nowStr,
		jobID, string(RecallJobStatusLeased), leaseToken,
	); err != nil {
		return classifySQLiteContextError(ctx, err)
	}
	return classifySQLiteContextError(ctx, tx.Commit())
}

// InvalidateRecallForSession invalidates pending/leased index/edit jobs for
// sessionID, creates a unique scoped delete job for each prior binding, and
// optionally enqueues an explicit deleteJob in the same transaction.
func (s *SQLiteSessionStore) InvalidateRecallForSession(ctx context.Context, sessionID, reason string, deleteJob *RecallWorkDescriptor) error {
	if sessionID == "" {
		return ErrEmptyID
	}
	if deleteJob != nil {
		if err := validateRecallDescriptor(*deleteJob); err != nil {
			return err
		}
	}

	tx, err := beginSQLiteWrite(ctx, s.db)
	if err != nil {
		return classifySQLiteContextError(ctx, err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.invalidateRecallForSessionTx(ctx, tx, sessionID, reason); err != nil {
		return err
	}
	if deleteJob != nil {
		if err := s.enqueueRecallJobsTx(ctx, tx, []RecallWorkDescriptor{*deleteJob}, time.Now().UTC()); err != nil {
			return err
		}
	}
	return classifySQLiteContextError(ctx, tx.Commit())
}

// invalidateRecallForSessionTx is invoked within DeleteSession's transaction
// (and InvalidateRecallForSession) to invalidate pending/leased index/edit jobs
// and enqueue a unique scoped delete job per prior (scope_key, session_id) binding.
func (s *SQLiteSessionStore) invalidateRecallForSessionTx(ctx context.Context, tx *sql.Tx, sessionID, reason string) error {
	if sessionID == "" {
		return nil
	}
	now := time.Now().UTC()
	nowStr := formatRecallTime(now)

	type scopeBinding struct {
		scopeKey     string
		metadataJSON string
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT scope_key, metadata_json FROM recall_outbox_jobs
		 WHERE session_id = ? AND kind IN (?, ?, ?)
		 ORDER BY updated_at DESC, job_id DESC`,
		sessionID, string(RecallJobKindIndex), string(RecallJobKindEdit), string(RecallJobKindRemove),
	)
	if err != nil {
		return classifySQLiteContextError(ctx, err)
	}
	defer rows.Close()
	seenScopes := make(map[string]struct{})
	var bindings []scopeBinding
	for rows.Next() {
		var b scopeBinding
		if err := rows.Scan(&b.scopeKey, &b.metadataJSON); err != nil {
			return classifySQLiteContextError(ctx, err)
		}
		if _, ok := seenScopes[b.scopeKey]; !ok {
			seenScopes[b.scopeKey] = struct{}{}
			bindings = append(bindings, b)
		}
	}
	if err := rows.Close(); err != nil {
		return classifySQLiteContextError(ctx, err)
	}
	if err := rows.Err(); err != nil {
		return classifySQLiteContextError(ctx, err)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE recall_outbox_jobs
		 SET status = ?, invalid_reason = ?, lease_owner = '', lease_token = '', lease_until = '', updated_at = ?
		 WHERE session_id = ? AND kind IN (?, ?, ?) AND status IN (?, ?)`,
		string(RecallJobStatusInvalidated), reason, nowStr,
		sessionID, string(RecallJobKindIndex), string(RecallJobKindEdit), string(RecallJobKindRemove),
		string(RecallJobStatusPending), string(RecallJobStatusLeased),
	); err != nil {
		return classifySQLiteContextError(ctx, err)
	}

	if len(bindings) == 0 {
		return nil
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
	return s.enqueueRecallJobsTx(ctx, tx, deleteJobs, now)
}

// InvalidateRecallForMessages invalidates only pending/leased index/edit jobs
// that reference any of messageIDs in sessionID. Independent jobs in the same
// session are left untouched.
func (s *SQLiteSessionStore) InvalidateRecallForMessages(ctx context.Context, sessionID string, messageIDs []int64, reason string) error {
	if sessionID == "" {
		return ErrEmptyID
	}
	if len(messageIDs) == 0 {
		return nil
	}
	tx, err := beginSQLiteWrite(ctx, s.db)
	if err != nil {
		return classifySQLiteContextError(ctx, err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, msgID := range messageIDs {
		if err := s.invalidateRecallForMessageTx(ctx, tx, sessionID, msgID, nil, reason); err != nil {
			return err
		}
	}
	return classifySQLiteContextError(ctx, tx.Commit())
}

// invalidateRecallForMessageTx invalidates pending/leased index/edit jobs
// referencing (sessionID, messageID) and, when msg is non-nil and still
// recall-projectable, auto-derives a deterministic edit job per prior scope
// binding preserving metadata and incrementing revision.
func (s *SQLiteSessionStore) invalidateRecallForMessageTx(ctx context.Context, tx *sql.Tx, sessionID string, messageID int64, msg *Message, reason string) error {
	if sessionID == "" || messageID <= 0 {
		return nil
	}
	now := time.Now().UTC()
	nowStr := formatRecallTime(now)

	type priorBinding struct {
		scopeKey     string
		turnID       string
		metadataJSON string
		maxRevision  int64
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT j.job_id, j.kind, j.status, j.scope_key, j.turn_id, j.metadata_json, r.revision
		 FROM recall_outbox_jobs j
		 JOIN recall_outbox_refs r ON r.job_id = j.job_id
		 WHERE r.session_id = ? AND r.message_id = ? AND j.kind IN (?, ?, ?)
		 ORDER BY r.revision DESC, j.updated_at DESC, j.job_id DESC`,
		sessionID, messageID, string(RecallJobKindIndex), string(RecallJobKindEdit), string(RecallJobKindRemove),
	)
	if err != nil {
		return classifySQLiteContextError(ctx, err)
	}
	defer rows.Close()
	byScope := make(map[string]priorBinding)
	var scopeOrder []string
	var invalidatedIndexJobIDs []string
	for rows.Next() {
		var jobID, kindStr, statusStr, scopeKey, turnID, metadataJSON string
		var rev int64
		if err := rows.Scan(&jobID, &kindStr, &statusStr, &scopeKey, &turnID, &metadataJSON, &rev); err != nil {
			return classifySQLiteContextError(ctx, err)
		}
		if existing, ok := byScope[scopeKey]; !ok {
			byScope[scopeKey] = priorBinding{
				scopeKey:     scopeKey,
				turnID:       turnID,
				metadataJSON: metadataJSON,
				maxRevision:  rev,
			}
			scopeOrder = append(scopeOrder, scopeKey)
		} else if rev > existing.maxRevision {
			existing.maxRevision = rev
			byScope[scopeKey] = existing
		}
		if RecallJobKind(kindStr) == RecallJobKindIndex &&
			(RecallJobStatus(statusStr) == RecallJobStatusPending || RecallJobStatus(statusStr) == RecallJobStatusLeased) {
			invalidatedIndexJobIDs = append(invalidatedIndexJobIDs, jobID)
		}
	}
	if err := rows.Close(); err != nil {
		return classifySQLiteContextError(ctx, err)
	}
	if err := rows.Err(); err != nil {
		return classifySQLiteContextError(ctx, err)
	}

	if len(scopeOrder) == 0 {
		return nil
	}

	// Preserve any other untouched messages in invalidated pending/leased index batches.
	var followUpJobs []RecallWorkDescriptor
	for _, origJobID := range invalidatedIndexJobIDs {
		origJob, err := s.loadRecallJobTx(ctx, tx, origJobID)
		if err != nil {
			return err
		}
		var remaining []RecallSourceRef
		for _, ref := range origJob.SourceRefs {
			refSession := ref.SessionID
			if refSession == "" {
				refSession = origJob.SessionID
			}
			if refSession == sessionID && ref.MessageID == messageID {
				continue
			}
			remaining = append(remaining, ref)
		}
		if len(remaining) > 0 {
			followUpJobs = append(followUpJobs, RecallWorkDescriptor{
				JobID:        recallRemainingIndexJobID(origJobID, messageID),
				ScopeKey:     origJob.ScopeKey,
				SessionID:    origJob.SessionID,
				Kind:         RecallJobKindIndex,
				TurnID:       origJob.TurnID,
				MetadataJSON: origJob.MetadataJSON,
				SourceRefs:   remaining,
			})
		}
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE recall_outbox_jobs
		 SET status = ?, invalid_reason = ?, lease_owner = '', lease_token = '', lease_until = '', updated_at = ?
		 WHERE kind IN (?, ?, ?) AND status IN (?, ?)
		   AND job_id IN (SELECT job_id FROM recall_outbox_refs WHERE session_id = ? AND message_id = ?)`,
		string(RecallJobStatusInvalidated), reason, nowStr,
		string(RecallJobKindIndex), string(RecallJobKindEdit), string(RecallJobKindRemove),
		string(RecallJobStatusPending), string(RecallJobStatusLeased),
		sessionID, messageID,
	); err != nil {
		return classifySQLiteContextError(ctx, err)
	}

	if msg != nil {
		child, err := readRecallChild(ctx, tx, sessionID, msg)
		if err != nil {
			return err
		}
		newHash := child.RecallMessageContentHash(msg)
		for _, scopeKey := range scopeOrder {
			b := byScope[scopeKey]
			nextRev := b.maxRevision + 1
			if newHash != "" {
				followUpJobs = append(followUpJobs, RecallWorkDescriptor{
					JobID:        recallEditJobID(scopeKey, sessionID, messageID, newHash, nextRev),
					ScopeKey:     scopeKey,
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
					JobID:        recallRemoveJobID(scopeKey, sessionID, messageID, nextRev),
					ScopeKey:     scopeKey,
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
	return s.enqueueRecallJobsTx(ctx, tx, followUpJobs, now)
}

// Read the child edge only for delegated inputs. Ordinary rows keep their original
// hash, and neither message metadata nor a client-supplied parent ID grants access.
func readRecallChild(ctx context.Context, q querier, id string, msg *Message) (ChildRecord, error) {
	if msg.InputOrigin != InputOriginAgent {
		return ChildRecord{}, nil
	}
	var data string
	err := q.QueryRowContext(ctx, `SELECT c.record FROM child_records c
		JOIN sessions s ON s.id = c.session_id AND s.parent_id = c.parent_session_id
		WHERE c.session_id = ? AND json_extract(s.execution_settings, '$.async_subagent') = 1`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return ChildRecord{}, nil
	}
	if err != nil {
		return ChildRecord{}, err
	}
	var child ChildRecord
	if err := json.Unmarshal([]byte(data), &child); err != nil {
		return ChildRecord{}, err
	}
	if child.Node.SessionID != id {
		return ChildRecord{}, nil
	}
	return child, nil
}

// ValidateRecallSource checks whether a single source reference still exists,
// is non-pending, is recall-projectable, and matches its recorded ContentHash.
func (s *SQLiteSessionStore) ValidateRecallSource(ctx context.Context, ref RecallSourceRef) (bool, error) {
	if ref.SessionID == "" || ref.MessageID <= 0 || ref.ContentHash == "" {
		return false, nil
	}
	msg, child, err := s.loadRecallMessageRow(ctx, ref.SessionID, ref.MessageID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if msg.Pending {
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

// RevalidateRecallJob checks all SourceRefs of job against current durable
// session_items without hydrating full session threads.
func (s *SQLiteSessionStore) RevalidateRecallJob(ctx context.Context, job RecallJob) (RecallSourceValidation, error) {
	var res RecallSourceValidation
	for _, ref := range job.SourceRefs {
		if (ref.SessionID != "" && ref.SessionID != job.SessionID) || ref.ContentHash == "" {
			res.ChangedIDs = append(res.ChangedIDs, ref.MessageID)
			continue
		}
		msg, child, err := s.loadRecallMessageRow(ctx, job.SessionID, ref.MessageID)
		if errors.Is(err, ErrNotFound) {
			res.MissingIDs = append(res.MissingIDs, ref.MessageID)
			continue
		}
		if err != nil {
			return RecallSourceValidation{}, err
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
// the messages referenced by job without hydrating full session threads.
func (s *SQLiteSessionStore) ReadRecallSources(ctx context.Context, job RecallJob) ([]RecallMessage, error) {
	out := make([]RecallMessage, 0, len(job.SourceRefs))
	for _, ref := range job.SourceRefs {
		if ref.SessionID != "" && ref.SessionID != job.SessionID {
			return nil, fmt.Errorf("%w: message %d references foreign session %q", ErrRecallSourceStale, ref.MessageID, ref.SessionID)
		}
		if ref.ContentHash == "" {
			return nil, fmt.Errorf("%w: message %d missing content hash", ErrRecallSourceStale, ref.MessageID)
		}
		msg, child, err := s.loadRecallMessageRow(ctx, job.SessionID, ref.MessageID)
		if errors.Is(err, ErrNotFound) {
			return nil, fmt.Errorf("%w: message %d missing", ErrRecallSourceStale, ref.MessageID)
		}
		if err != nil {
			return nil, err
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
func (s *SQLiteSessionStore) ListRecallJobs(ctx context.Context, scopeKey, sessionID string, status RecallJobStatus) ([]RecallJob, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT job_id FROM recall_outbox_jobs
		 WHERE (? = '' OR scope_key = ?)
		   AND (? = '' OR session_id = ?)
		   AND (? = '' OR status = ?)
		 ORDER BY created_at ASC, job_id ASC`,
		scopeKey, scopeKey, sessionID, sessionID, string(status), string(status),
	)
	if err != nil {
		return nil, classifySQLiteContextError(ctx, err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, classifySQLiteContextError(ctx, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return nil, classifySQLiteContextError(ctx, err)
	}
	if err := rows.Err(); err != nil {
		return nil, classifySQLiteContextError(ctx, err)
	}

	out := make([]RecallJob, 0, len(ids))
	for _, id := range ids {
		job, err := s.loadRecallJob(ctx, s.db, id)
		if err != nil {
			return nil, err
		}
		out = append(out, job)
	}
	return out, nil
}

func (s *SQLiteSessionStore) loadRecallJobTx(ctx context.Context, tx *sql.Tx, jobID string) (RecallJob, error) {
	return s.loadRecallJob(ctx, tx, jobID)
}

func (s *SQLiteSessionStore) loadRecallJob(ctx context.Context, q querier, jobID string) (RecallJob, error) {
	var job RecallJob
	var kindStr, statusStr, leaseUntilStr, availableAtStr, createdAtStr, updatedAtStr string
	err := q.QueryRowContext(ctx,
		`SELECT job_id, scope_key, session_id, kind, turn_id, metadata_json,
		        status, attempts, max_attempts, lease_owner, lease_token, lease_until,
		        available_at, last_error, invalid_reason, created_at, updated_at
		 FROM recall_outbox_jobs WHERE job_id = ?`,
		jobID,
	).Scan(
		&job.JobID, &job.ScopeKey, &job.SessionID, &kindStr, &job.TurnID, &job.MetadataJSON,
		&statusStr, &job.Attempts, &job.MaxAttempts, &job.LeaseOwner, &job.LeaseToken, &leaseUntilStr,
		&availableAtStr, &job.LastError, &job.InvalidReason, &createdAtStr, &updatedAtStr,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return RecallJob{}, ErrNotFound
	}
	if err != nil {
		return RecallJob{}, classifySQLiteContextError(ctx, err)
	}
	job.Kind = RecallJobKind(kindStr)
	job.Status = RecallJobStatus(statusStr)
	job.LeaseUntil = parseRecallTime(leaseUntilStr)
	job.AvailableAt = parseRecallTime(availableAtStr)
	job.CreatedAt = parseRecallTime(createdAtStr)
	job.UpdatedAt = parseRecallTime(updatedAtStr)

	rows, err := q.QueryContext(ctx,
		`SELECT session_id, message_id, content_hash, revision
		 FROM recall_outbox_refs WHERE job_id = ? ORDER BY message_id ASC`,
		jobID,
	)
	if err != nil {
		return RecallJob{}, classifySQLiteContextError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		var ref RecallSourceRef
		if err := rows.Scan(&ref.SessionID, &ref.MessageID, &ref.ContentHash, &ref.Revision); err != nil {
			return RecallJob{}, classifySQLiteContextError(ctx, err)
		}
		job.SourceRefs = append(job.SourceRefs, ref)
	}
	if err := rows.Close(); err != nil {
		return RecallJob{}, classifySQLiteContextError(ctx, err)
	}
	if err := rows.Err(); err != nil {
		return RecallJob{}, classifySQLiteContextError(ctx, err)
	}
	return job, nil
}

func (s *SQLiteSessionStore) loadRecallMessageRow(ctx context.Context, sessionID string, messageID int64) (*Message, ChildRecord, error) {
	var (
		agentName     sql.NullString
		messageJSON   sql.NullString
		implicit      sql.NullBool
		pending       sql.NullBool
		accepted      sql.NullBool
		turnID        sql.NullString
		inputMode     sql.NullString
		inputOrigin   sql.NullString
		senderID      sql.NullString
		senderName    sql.NullString
		reportOutcome sql.NullString
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT agent_name, message_json, implicit, actor_pending, actor_accepted,
		        actor_turn_id, actor_input_mode, input_origin, sender_id, sender_name, report_outcome
		 FROM session_items
		 WHERE session_id = ? AND id = ? AND item_type = 'message'`,
		sessionID, messageID,
	).Scan(
		&agentName, &messageJSON, &implicit, &pending, &accepted,
		&turnID, &inputMode, &inputOrigin, &senderID, &senderName, &reportOutcome,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ChildRecord{}, ErrNotFound
	}
	if err != nil {
		return nil, ChildRecord{}, classifySQLiteContextError(ctx, err)
	}
	msg := &Message{
		ID:            messageID,
		AgentName:     agentName.String,
		Implicit:      implicit.Bool,
		Pending:       pending.Bool,
		Accepted:      accepted.Bool,
		TurnID:        turnID.String,
		InputMode:     inputMode.String,
		InputOrigin:   InputOrigin(inputOrigin.String),
		SenderID:      senderID.String,
		SenderName:    senderName.String,
		ReportOutcome: ReportOutcome(reportOutcome.String),
	}
	if messageJSON.Valid && messageJSON.String != "" {
		if err := unmarshalStoredMessage([]byte(messageJSON.String), msg); err != nil {
			return nil, ChildRecord{}, fmt.Errorf("decoding message %d: %w", messageID, err)
		}
	}
	child, err := readRecallChild(ctx, s.db, sessionID, msg)
	return msg, child, err
}
