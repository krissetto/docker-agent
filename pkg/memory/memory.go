package memory

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Sentinel errors returned by Store implementations.
var (
	ErrNotFound        = errors.New("memory: not found")
	ErrConflict        = errors.New("memory: revision conflict")
	ErrInvalidArgument = errors.New("memory: invalid argument")
)

// Tier represents the curated storage tier of a memory fact.
type Tier string

const (
	// TierContext holds curated facts injected into prompt context.
	TierContext Tier = "context"
	// TierLongTerm holds curated facts stored for on-demand recall.
	TierLongTerm Tier = "long_term"
)

// Valid reports whether t is a supported curated tier.
func (t Tier) Valid() bool {
	return t == TierContext || t == TierLongTerm
}

// Record kinds for index collections and search queries.
const (
	KindFact = "fact"
	KindChat = "chat"
)

// ValidKind reports whether kind is a supported search/index kind.
func ValidKind(kind string) bool {
	return kind == KindFact || kind == KindChat
}

// FactOp is the operation performed by a FactChange.
type FactOp string

const (
	FactOpUpsert FactOp = "upsert"
	FactOpDelete FactOp = "delete"
)

// EffectiveOp returns the normalized operation (empty defaults to FactOpUpsert).
func (op FactOp) EffectiveOp() FactOp {
	if op == "" {
		return FactOpUpsert
	}
	return op
}

// Valid reports whether op is a supported fact operation.
func (op FactOp) Valid() bool {
	eff := op.EffectiveOp()
	return eff == FactOpUpsert || eff == FactOpDelete
}

// Fact is a curated memory item stored within an opaque namespace scope.
type Fact struct {
	ID              string    `json:"id"`
	Key             string    `json:"key"`
	Text            string    `json:"text"`
	Category        string    `json:"category,omitempty"`
	Tier            Tier      `json:"tier"`
	Revision        int64     `json:"revision"`
	SourceRequestID string    `json:"source_request_id,omitempty"`
	CreatedAt       time.Time `json:"created_at,omitzero"`
	UpdatedAt       time.Time `json:"updated_at,omitzero"`
}

// FactChange describes a single optimistic fact mutation in an ApplyFacts batch.
type FactChange struct {
	Op               FactOp `json:"op,omitempty"`
	Key              string `json:"key"`
	Text             string `json:"text,omitempty"`
	Category         string `json:"category,omitempty"`
	Tier             Tier   `json:"tier,omitempty"`
	ExpectedRevision *int64 `json:"expected_revision,omitempty"`
}

// Validate checks that a FactChange has valid fields for its operation.
func (c FactChange) Validate() error {
	if !c.Op.Valid() {
		return fmt.Errorf("%w: unsupported fact op %q", ErrInvalidArgument, c.Op)
	}
	if strings.TrimSpace(c.Key) == "" {
		return fmt.Errorf("%w: fact key is required", ErrInvalidArgument)
	}
	if c.ExpectedRevision != nil && *c.ExpectedRevision < 0 {
		return fmt.Errorf("%w: expected revision must be >= 0", ErrInvalidArgument)
	}
	if c.Op.EffectiveOp() == FactOpUpsert {
		if strings.TrimSpace(c.Text) == "" {
			return fmt.Errorf("%w: fact text is required for upsert", ErrInvalidArgument)
		}
		if !c.Tier.Valid() {
			return fmt.Errorf("%w: invalid tier %q (must be %q or %q)", ErrInvalidArgument, c.Tier, TierContext, TierLongTerm)
		}
	}
	return nil
}

// ListFactsOptions filters facts returned by Store.ListFacts.
type ListFactsOptions struct {
	Tier     Tier
	Category string
	Limit    int
}

// ChatMessage is an indexed conversational message stored separately from curated facts.
type ChatMessage struct {
	Scope     string            `json:"scope"`
	ThreadID  string            `json:"thread_id"`
	MessageID string            `json:"message_id"`
	Role      string            `json:"role,omitempty"`
	Content   string            `json:"content"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	Revision  int64             `json:"revision"`
	CreatedAt time.Time         `json:"created_at,omitzero"`
	UpdatedAt time.Time         `json:"updated_at,omitzero"`
}

// Validate checks that a ChatMessage has the required identity fields.
func (m ChatMessage) Validate() error {
	if err := ValidateScope(m.Scope); err != nil {
		return err
	}
	if strings.TrimSpace(m.ThreadID) == "" {
		return fmt.Errorf("%w: thread_id is required", ErrInvalidArgument)
	}
	if strings.TrimSpace(m.MessageID) == "" {
		return fmt.Errorf("%w: message_id is required", ErrInvalidArgument)
	}
	return nil
}

// SearchQuery configures hybrid FTS + vector search over a single kind within a scope.
type SearchQuery struct {
	Scope          string
	Text           string
	Kind           string
	ThreadID       string
	Category       string
	Tier           Tier
	VectorQueries  map[string][]float64
	Limit          int
	RRFK           int
	CandidateLimit int
}

// Validate checks that SearchQuery has a valid scope, explicit kind, and valid optional filters.
func (q SearchQuery) Validate() error {
	if err := ValidateScope(q.Scope); err != nil {
		return err
	}
	if !ValidKind(q.Kind) {
		return fmt.Errorf("%w: kind must be %q or %q", ErrInvalidArgument, KindFact, KindChat)
	}
	if q.Tier != "" && !q.Tier.Valid() {
		return fmt.Errorf("%w: invalid tier %q", ErrInvalidArgument, q.Tier)
	}
	if q.Limit < 0 {
		return fmt.Errorf("%w: limit must be >= 0", ErrInvalidArgument)
	}
	return nil
}

// SearchHit represents a ranked search result from Store.Search.
type SearchHit struct {
	Kind      string            `json:"kind"`
	ID        string            `json:"id"`
	Key       string            `json:"key,omitempty"`
	ThreadID  string            `json:"thread_id,omitempty"`
	MessageID string            `json:"message_id,omitempty"`
	Content   string            `json:"content"`
	Category  string            `json:"category,omitempty"`
	Tier      Tier              `json:"tier,omitempty"`
	Score     float64           `json:"score"`
	Ranks     map[string]int    `json:"ranks,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	Revision  int64             `json:"revision"`
}

// EmbeddingTarget identifies a record whose vector is missing or stale for a model space.
type EmbeddingTarget struct {
	RecordID   string `json:"record_id"`
	Collection string `json:"collection"`
	Content    string `json:"content"`
	Revision   int64  `json:"revision"`
}

// VectorUpdate carries an embedding vector for a specific record revision and model space.
type VectorUpdate struct {
	RecordID   string    `json:"record_id"`
	ModelSpace string    `json:"model_space"`
	Values     []float64 `json:"values"`
	Revision   int64     `json:"revision"`
}

// ValidateScope ensures the opaque namespace scope is non-empty.
func ValidateScope(scope string) error {
	if strings.TrimSpace(scope) == "" {
		return fmt.Errorf("%w: scope is required", ErrInvalidArgument)
	}
	return nil
}

// Store is the portable memory domain storage interface.
type Store interface {
	// Context returns curated TierContext facts for the opaque scope, up to limit.
	Context(ctx context.Context, scope string, limit int) ([]Fact, error)

	// ApplyFacts validates all changes, enforces optimistic concurrency, and persists
	// the exactly-once request receipt (including for empty/no-op batches) in a single transaction.
	ApplyFacts(ctx context.Context, scope, requestID string, changes []FactChange) error

	// GetFact retrieves a single curated fact by (scope, key).
	GetFact(ctx context.Context, scope, key string) (Fact, error)

	// ListFacts lists curated facts in scope matching opts.
	ListFacts(ctx context.Context, scope string, opts ListFactsOptions) ([]Fact, error)

	// UpsertChat inserts or replaces a chat message and updates its search index record.
	UpsertChat(ctx context.Context, msg ChatMessage) error

	// EditChat updates an existing chat message's content/metadata, bumps revision, and re-indexes it.
	EditChat(ctx context.Context, msg ChatMessage) error

	// DeleteChat removes a single chat message and its search index record.
	DeleteChat(ctx context.Context, scope, threadID, messageID string) error

	// ForgetChat removes all chat messages and index records for a specific threadID in scope.
	// A blank threadID returns ErrInvalidArgument and never purges all chat.
	ForgetChat(ctx context.Context, scope, threadID string) error

	// Search executes hybrid FTS/vector search over q.Kind (KindFact or KindChat) within q.Scope.
	Search(ctx context.Context, q SearchQuery) ([]SearchHit, error)

	// ListPendingEmbeddingsFor returns targeted records from recordIDs within scope that lack
	// an up-to-date vector in modelSpace. It never enumerates unrequested history.
	ListPendingEmbeddingsFor(ctx context.Context, scope, modelSpace string, recordIDs []string) ([]EmbeddingTarget, error)

	// UpsertVectors stores embedding vectors for the given records.
	UpsertVectors(ctx context.Context, vectors []VectorUpdate) error

	// Close releases any underlying storage resources.
	Close() error
}
