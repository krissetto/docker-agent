package index

import (
	"context"
	"errors"
	"time"
)

var (
	// ErrEmptyID is returned when a record or vector operation is missing a required ID.
	ErrEmptyID = errors.New("record ID cannot be empty")
	// ErrEmptyCollection is returned when a search query is missing a required collection.
	ErrEmptyCollection = errors.New("collection cannot be empty")
	// ErrNotFound is returned when a requested or referenced record does not exist or is tombstoned.
	ErrNotFound = errors.New("record not found")
	// ErrStaleRevision is returned when a write or delete carries a revision older than
	// (or, for tombstones/fences, superseded by) the persisted state.
	ErrStaleRevision = errors.New("stale record revision")
	// ErrInvalidRevision is returned when a revision-fenced operation receives a non-positive revision.
	ErrInvalidRevision = errors.New("revision must be positive")
	// ErrEmptyModelSpace is returned when a vector operation is missing a model space identifier.
	ErrEmptyModelSpace = errors.New("model space cannot be empty")
	// ErrEmptyVector is returned when a vector operation has no embedding values.
	ErrEmptyVector = errors.New("vector values cannot be empty")
	// ErrDimensionMismatch is returned when a vector's dimensionality does not match
	// the model space's established dimensionality.
	ErrDimensionMismatch = errors.New("vector dimension mismatch")
)

// Embedder generates vector embeddings for text.
// It matches *pkg/rag/embed.Embedder without importing pkg/model/provider.
type Embedder interface {
	Embed(ctx context.Context, text string) ([]float64, int64, error)
	EmbedBatch(ctx context.Context, texts []string) ([][]float64, int64, error)
}

// Record represents an indexable record or chunk.
type Record struct {
	ID         string
	Collection string
	ParentID   string // Optional logical record/document ID when chunked (defaults to ID)
	ChunkIndex int
	Content    string
	Metadata   map[string]string
	Revision   int64
	UpdatedAt  time.Time
}

// Vector represents an embedding vector bound to a record revision and model space.
type Vector struct {
	RecordID   string
	ModelSpace string
	Values     []float64
	Revision   int64
}

// BM25Query configures a lexical BM25 search.
// Collection is required (searches fail closed when empty).
// Collection and Filters are applied before ranking.
type BM25Query struct {
	Text       string
	Collection string
	Filters    map[string][]string // Metadata equality / one-of filters applied before rank
	Limit      int
	Threshold  float64
}

// VectorQuery configures a cosine similarity search within a single model space.
// Collection is required (searches fail closed when empty).
// Collection and Filters are applied before ranking.
type VectorQuery struct {
	ModelSpace string
	Embedding  []float64
	Collection string
	Filters    map[string][]string // Metadata equality / one-of filters applied before rank
	Limit      int
	Threshold  float64
}

// HybridQuery configures a multi-leg search combining optional BM25 and one or more
// vector model spaces using Reciprocal Rank Fusion (RRF).
// Collection is required (searches fail closed when empty).
// Collection and Filters are applied to every leg before ranking.
type HybridQuery struct {
	Text            string
	Collection      string
	Filters         map[string][]string // Metadata equality / one-of filters applied before rank
	VectorQueries   map[string][]float64
	Limit           int
	RRFK            int
	VectorThreshold float64
	BM25Threshold   float64
	CandidateLimit  int
}

// SearchResult represents a matched record with its relevance/fusion score.
type SearchResult struct {
	Record Record
	Score  float64
	Ranks  map[string]int
}

// Store defines the generic record, vector, and hybrid search index contract.
type Store interface {
	Upsert(ctx context.Context, rec Record) error
	Get(ctx context.Context, id string) (Record, error)
	Delete(ctx context.Context, id string) error
	DeleteAt(ctx context.Context, id string, revision int64) error
	Replace(ctx context.Context, collection, parentID string, recs []Record) error

	UpsertVector(ctx context.Context, vec Vector) error
	DeleteVectorsByRecord(ctx context.Context, recordID string) error
	DeleteVectorsByModelSpace(ctx context.Context, modelSpace string) error

	SearchBM25(ctx context.Context, q BM25Query) ([]SearchResult, error)
	SearchVector(ctx context.Context, q VectorQuery) ([]SearchResult, error)
	SearchHybrid(ctx context.Context, q HybridQuery) ([]SearchResult, error)

	Close() error
}
