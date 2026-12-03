package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/docker/docker-agent/pkg/chat"
)

const (
	// recallTimeFormat uses fixed-width UTC RFC3339Nano so SQLite text
	// comparisons on available_at and lease_until are strictly monotonic.
	recallTimeFormat        = "2006-01-02T15:04:05.000000000Z"
	defaultRecallLease      = 30 * time.Second
	defaultRecallClaimLimit = 1
)

var (
	// ErrRecallLeaseMismatch is returned when an ack, renew, or retry does not
	// match the job's active lease token or the job is no longer leased.
	ErrRecallLeaseMismatch = errors.New("recall job lease mismatch")

	// ErrRecallInvalidDescriptor is returned when a recall work descriptor is
	// missing required identity or scope fields.
	ErrRecallInvalidDescriptor = errors.New("invalid recall work descriptor")

	// ErrRecallEmptyScope is returned when a worker attempts to claim recall
	// jobs without specifying a runtime/team config scope key.
	ErrRecallEmptyScope = errors.New("recall scope key cannot be empty")

	// ErrRecallSourceStale is returned by ReadRecallSources when one or more
	// referenced messages are missing, non-projectable, pending, or no longer
	// match their recorded content hash.
	ErrRecallSourceStale = errors.New("recall source stale")
)

// RecallJobKind identifies the type of recall projection work.
type RecallJobKind string

const (
	RecallJobKindIndex  RecallJobKind = "index"
	RecallJobKindEdit   RecallJobKind = "edit"
	RecallJobKindRemove RecallJobKind = "remove"
	RecallJobKindDelete RecallJobKind = "delete"
)

// RecallJobStatus tracks the lifecycle of a durable recall outbox job.
type RecallJobStatus string

const (
	RecallJobStatusPending     RecallJobStatus = "pending"
	RecallJobStatusLeased      RecallJobStatus = "leased"
	RecallJobStatusCompleted   RecallJobStatus = "completed"
	RecallJobStatusFailed      RecallJobStatus = "failed"
	RecallJobStatusInvalidated RecallJobStatus = "invalidated"
)

// RecallMessage is a detached, projected message loaded for recall workers or
// search verification without hydrating full session threads.
type RecallMessage struct {
	MessageID int64  `json:"message_id"`
	Role      string `json:"role"`
	Text      string `json:"text"`
	AgentName string `json:"agent_name,omitempty"`
}

// RecallSourceRef is a stable, compact reference to a durable message row.
// It intentionally excludes raw transcript text; workers reload and revalidate
// the message from session_items using MessageID and ContentHash.
type RecallSourceRef struct {
	SessionID   string `json:"session_id"`
	MessageID   int64  `json:"message_id"`
	ContentHash string `json:"content_hash"`
	Revision    int64  `json:"revision,omitempty"`
}

// RecallWorkDescriptor is the small unique work item enqueued atomically with
// session settlement or invalidation.
type RecallWorkDescriptor struct {
	JobID        string            `json:"job_id"`
	ScopeKey     string            `json:"scope_key"`
	SessionID    string            `json:"session_id"`
	Kind         RecallJobKind     `json:"kind"`
	TurnID       string            `json:"turn_id,omitempty"`
	SourceRefs   []RecallSourceRef `json:"source_refs,omitempty"`
	MetadataJSON string            `json:"metadata_json,omitempty"`
}

// RecallJob is a persisted recall outbox job with lease and retry state.
type RecallJob struct {
	RecallWorkDescriptor

	Status        RecallJobStatus `json:"status"`
	Attempts      int             `json:"attempts"`
	MaxAttempts   int             `json:"max_attempts"`
	LeaseOwner    string          `json:"lease_owner,omitempty"`
	LeaseToken    string          `json:"lease_token,omitempty"`
	LeaseUntil    time.Time       `json:"lease_until,omitzero"`
	AvailableAt   time.Time       `json:"available_at"`
	LastError     string          `json:"last_error,omitempty"`
	InvalidReason string          `json:"invalid_reason,omitempty"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
}

// RecallClaimOptions configures scoped job claiming for a recall worker.
type RecallClaimOptions struct {
	ScopeKey      string
	WorkerID      string
	LeaseDuration time.Duration
	Limit         int
	Now           time.Time
}

// RecallRetryOptions configures retry/dead-letter transitions for a leased job.
type RecallRetryOptions struct {
	Backoff     time.Duration
	LastError   string
	MaxAttempts int
	Now         time.Time
}

// RecallSourceValidation reports whether a job's source references still match
// the current durable session state.
type RecallSourceValidation struct {
	Valid         bool
	MissingIDs    []int64
	ChangedIDs    []int64
	PendingIDs    []int64
	InvalidReason string
}

// RecallOutboxStore is the optional durable recall outbox/projection capability
// implemented by both SQLiteSessionStore and InMemorySessionStore.
type RecallOutboxStore interface {
	SettleSessionWithRecall(ctx context.Context, sess *Session, jobs []RecallWorkDescriptor) error
	EnqueueRecallJobs(ctx context.Context, jobs []RecallWorkDescriptor) error
	ClaimRecallJobs(ctx context.Context, opts RecallClaimOptions) ([]RecallJob, error)
	RenewRecallLease(ctx context.Context, jobID, leaseToken string, leaseDuration time.Duration, now time.Time) error
	AckRecallJob(ctx context.Context, jobID, leaseToken string, now time.Time) error
	RetryRecallJob(ctx context.Context, jobID, leaseToken string, opts RecallRetryOptions) error
	InvalidateRecallForSession(ctx context.Context, sessionID, reason string, deleteJob *RecallWorkDescriptor) error
	InvalidateRecallForMessages(ctx context.Context, sessionID string, messageIDs []int64, reason string) error
	RevalidateRecallJob(ctx context.Context, job RecallJob) (RecallSourceValidation, error)
	ValidateRecallSource(ctx context.Context, ref RecallSourceRef) (bool, error)
	ReadRecallSources(ctx context.Context, job RecallJob) ([]RecallMessage, error)
	ListRecallJobs(ctx context.Context, scopeKey, sessionID string, status RecallJobStatus) ([]RecallJob, error)
}

// RecallProjectMessage projects visible chat without granting access to any agent-origin input.
func RecallProjectMessage(msg *Message) (role, text string) {
	return (ChildRecord{}).RecallProjectMessage(msg)
}

// RecallProjectMessage also admits direct-parent tasks when called on the
// recipient's trusted child record. A task is never attributed to the human.
func (child ChildRecord) RecallProjectMessage(msg *Message) (role, text string) {
	if msg == nil || msg.Pending || msg.Implicit || msg.DisplayOnly || msg.ReportOutcome != "" {
		return "", ""
	}
	switch msg.Message.Role {
	case chat.MessageRoleUser:
		switch msg.InputOrigin {
		case InputOriginUser:
			role = string(chat.MessageRoleUser)
		case InputOriginAgent:
			if child.Node.SessionID == "" || child.ParentSessionID == "" || msg.SenderID == "" ||
				(msg.SenderID != child.ParentSessionID && msg.SenderID != string(child.Node.Parent)) {
				return "", ""
			}
			role = string(InputOriginAgent)
		default:
			return "", ""
		}
		if len(msg.Message.MultiContent) > 0 {
			var parts []string
			for _, part := range msg.Message.MultiContent {
				if part.Type == chat.MessagePartTypeText && strings.TrimSpace(part.Text) != "" {
					parts = append(parts, part.Text)
				}
			}
			text = strings.Join(parts, "\n")
		} else {
			text = msg.Message.Content
		}
		if strings.TrimSpace(text) == "" {
			return "", ""
		}
		return role, text

	case chat.MessageRoleAssistant:
		if msg.InputOrigin == InputOriginAgent || msg.InputOrigin == InputOriginRuntime {
			return "", ""
		}
		if len(msg.Message.Presentation) > 0 {
			var parts []string
			for _, part := range msg.Message.Presentation {
				if part.Type == chat.AssistantPartContent && strings.TrimSpace(part.Text) != "" {
					parts = append(parts, part.Text)
				}
			}
			text = strings.Join(parts, "\n")
		} else {
			text = msg.Message.Content
		}
		if strings.TrimSpace(text) == "" {
			return "", ""
		}
		return string(chat.MessageRoleAssistant), text

	default:
		return "", ""
	}
}

type recallMessageProjection struct {
	SenderID  string `json:"sender_id,omitempty"`
	AgentName string `json:"agent_name,omitempty"`
	Role      string `json:"role"`
	Text      string `json:"text"`
}

// RecallMessageContentHash returns a deterministic SHA-256 hex digest of the
// projected message content used for source revalidation without storing raw
// transcripts in recall work descriptors. Returns "" if the message is not
// eligible for recall projection.
func RecallMessageContentHash(msg *Message) string {
	return (ChildRecord{}).RecallMessageContentHash(msg)
}

// RecallMessageContentHash binds a delegated task to its actual origin and sender.
func (child ChildRecord) RecallMessageContentHash(msg *Message) string {
	role, text := child.RecallProjectMessage(msg)
	if role == "" || text == "" {
		return ""
	}
	proj := recallMessageProjection{
		AgentName: msg.AgentName,
		Role:      role,
		Text:      text,
	}
	if msg.InputOrigin == InputOriginAgent {
		proj.SenderID = msg.SenderID
	}
	b, _ := json.Marshal(proj)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func validateRecallDescriptor(d RecallWorkDescriptor) error {
	if d.JobID == "" {
		return fmt.Errorf("%w: job_id is required", ErrRecallInvalidDescriptor)
	}
	if d.ScopeKey == "" {
		return fmt.Errorf("%w: scope_key is required", ErrRecallInvalidDescriptor)
	}
	if d.SessionID == "" {
		return fmt.Errorf("%w: session_id is required", ErrRecallInvalidDescriptor)
	}
	if d.Kind == "" {
		return fmt.Errorf("%w: kind is required", ErrRecallInvalidDescriptor)
	}
	for _, ref := range d.SourceRefs {
		if ref.MessageID <= 0 {
			return fmt.Errorf("%w: source_ref message_id must be positive", ErrRecallInvalidDescriptor)
		}
		if ref.SessionID != "" && ref.SessionID != d.SessionID {
			return fmt.Errorf("%w: source_ref session_id %q does not match job session_id %q", ErrRecallInvalidDescriptor, ref.SessionID, d.SessionID)
		}
		if d.Kind != RecallJobKindDelete && d.Kind != RecallJobKindRemove && ref.ContentHash == "" {
			return fmt.Errorf("%w: source_ref content_hash is required", ErrRecallInvalidDescriptor)
		}
	}
	return nil
}

func recallDeleteJobID(scopeKey, sessionID string) string {
	sum := sha256.Sum256([]byte("delete\x00" + scopeKey + "\x00" + sessionID))
	return "recall-del-" + hex.EncodeToString(sum[:12])
}

func recallEditJobID(scopeKey, sessionID string, messageID int64, contentHash string, revision int64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("edit\x00%s\x00%s\x00%d\x00%s\x00%d", scopeKey, sessionID, messageID, contentHash, revision)))
	return "recall-edit-" + hex.EncodeToString(sum[:12])
}

func recallRemoveJobID(scopeKey, sessionID string, messageID, revision int64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("remove\x00%s\x00%s\x00%d\x00%d", scopeKey, sessionID, messageID, revision)))
	return "recall-rem-" + hex.EncodeToString(sum[:12])
}

func recallRemainingIndexJobID(origJobID string, editedMessageID int64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("rem-idx\x00%s\x00%d", origJobID, editedMessageID)))
	return "recall-idx-" + hex.EncodeToString(sum[:12])
}

func normalizeRecallNow(now time.Time) time.Time {
	if now.IsZero() {
		return time.Now().UTC()
	}
	return now.UTC()
}

func formatRecallTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(recallTimeFormat)
}

func parseRecallTime(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	if t, err := time.Parse(recallTimeFormat, raw); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

func cloneRecallSourceRefs(refs []RecallSourceRef) []RecallSourceRef {
	if len(refs) == 0 {
		return nil
	}
	out := make([]RecallSourceRef, len(refs))
	copy(out, refs)
	return out
}

func cloneRecallJob(j *RecallJob) RecallJob {
	cp := *j
	cp.SourceRefs = cloneRecallSourceRefs(j.SourceRefs)
	return cp
}
