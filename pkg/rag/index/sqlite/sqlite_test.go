package sqlite_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/rag/index"
	indexsqlite "github.com/docker/docker-agent/pkg/rag/index/sqlite"
	"github.com/docker/docker-agent/pkg/sqliteutil"
)

func openTestStore(t *testing.T) *indexsqlite.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "index.db")
	s, err := indexsqlite.Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s
}

func TestBorrowedDB_CloseDoesNotCloseCallerDB(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "shared.db")
	db, err := sqliteutil.OpenDBWithImmediateTransactions(t.Context(), path)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	s := indexsqlite.New(db)
	require.NoError(t, s.EnsureSchema(t.Context()))
	require.NoError(t, s.Upsert(t.Context(), index.Record{
		ID:         "r1",
		Collection: "mem",
		Content:    "borrowed db test",
		Revision:   1,
	}))

	// Closing the borrowed Store must be a no-op on db.
	require.NoError(t, s.Close())
	require.NoError(t, db.PingContext(t.Context()))

	got, err := s.Get(t.Context(), "r1")
	require.NoError(t, err)
	assert.Equal(t, "borrowed db test", got.Content)
}

func TestRevisionFencesAndPersistedTombstones(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	ctx := t.Context()

	// Upsert at revision 2.
	require.NoError(t, s.Upsert(ctx, index.Record{
		ID:         "m1",
		Collection: "memories",
		Content:    "likes espresso",
		Metadata:   map[string]string{"thread": "t1"},
		Revision:   2,
	}))

	// Older revision is rejected.
	err := s.Upsert(ctx, index.Record{
		ID:         "m1",
		Collection: "memories",
		Content:    "stale",
		Revision:   1,
	})
	require.ErrorIs(t, err, index.ErrStaleRevision)

	// Older DeleteAt is rejected.
	err = s.DeleteAt(ctx, "m1", 1)
	require.ErrorIs(t, err, index.ErrStaleRevision)

	// DeleteAt revision 3 persists a tombstone.
	require.NoError(t, s.DeleteAt(ctx, "m1", 3))

	_, err = s.Get(ctx, "m1")
	require.ErrorIs(t, err, index.ErrNotFound)

	// Cannot resurrect at <= tombstone revision (3).
	err = s.Upsert(ctx, index.Record{
		ID:       "m1",
		Content:  "resurrect-stale",
		Revision: 3,
	})
	require.ErrorIs(t, err, index.ErrStaleRevision)

	// Cannot attach vector to tombstoned record.
	err = s.UpsertVector(ctx, index.Vector{
		RecordID:   "m1",
		ModelSpace: "space-a",
		Values:     []float64{1, 0},
		Revision:   3,
	})
	require.ErrorIs(t, err, index.ErrStaleRevision)

	// Can resurrect at > tombstone revision (4).
	require.NoError(t, s.Upsert(ctx, index.Record{
		ID:         "m1",
		Collection: "memories",
		Content:    "likes pour over",
		Revision:   4,
	}))
	got, err := s.Get(ctx, "m1")
	require.NoError(t, err)
	assert.Equal(t, int64(4), got.Revision)
	assert.Equal(t, "likes pour over", got.Content)

	// DeleteAt on a never-seen ID still fences future stale upserts.
	require.NoError(t, s.DeleteAt(ctx, "m-never", 5))
	err = s.Upsert(ctx, index.Record{ID: "m-never", Content: "late", Revision: 5})
	require.ErrorIs(t, err, index.ErrStaleRevision)
}

func TestVectorRevisionFencingAndDimensions(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	ctx := t.Context()

	require.NoError(t, s.Upsert(ctx, index.Record{
		ID:         "r1",
		Collection: "test",
		Content:    "vector fencing",
		Revision:   1,
	}))
	require.NoError(t, s.UpsertVector(ctx, index.Vector{
		RecordID:   "r1",
		ModelSpace: "m1",
		Values:     []float64{1, 0, 0},
		Revision:   1,
	}))

	// Advance record to revision 2 -> evicts rev 1 vector.
	require.NoError(t, s.Upsert(ctx, index.Record{
		ID:         "r1",
		Collection: "test",
		Content:    "vector fencing v2",
		Revision:   2,
	}))

	res, err := s.SearchVector(ctx, index.VectorQuery{
		Collection: "test",
		ModelSpace: "m1",
		Embedding:  []float64{1, 0, 0},
		Limit:      5,
	})
	require.NoError(t, err)
	assert.Empty(t, res)

	// Stale vector at rev 1 is rejected.
	err = s.UpsertVector(ctx, index.Vector{
		RecordID:   "r1",
		ModelSpace: "m1",
		Values:     []float64{1, 0, 0},
		Revision:   1,
	})
	require.ErrorIs(t, err, index.ErrStaleRevision)

	// Dimension mismatch in same model space is rejected.
	err = s.UpsertVector(ctx, index.Vector{
		RecordID:   "r1",
		ModelSpace: "m1",
		Values:     []float64{1, 0},
		Revision:   2,
	})
	require.ErrorIs(t, err, index.ErrDimensionMismatch)

	// Different model space can use different dimensions.
	require.NoError(t, s.UpsertVector(ctx, index.Vector{
		RecordID:   "r1",
		ModelSpace: "m2",
		Values:     []float64{0, 1},
		Revision:   2,
	}))
}

func TestCallerTxAtomicityAndReplace(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "tx.db")
	db, err := sqliteutil.OpenDBWithImmediateTransactions(t.Context(), path)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	_, err = db.ExecContext(t.Context(), `CREATE TABLE receipts (id TEXT PRIMARY KEY)`)
	require.NoError(t, err)

	s := indexsqlite.New(db)
	require.NoError(t, s.EnsureSchema(t.Context()))

	// Rollback rolls back both caller table and index writes.
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), `INSERT INTO receipts (id) VALUES ('rcpt-1')`)
	require.NoError(t, err)
	require.NoError(t, s.UpsertTx(t.Context(), tx, index.Record{
		ID:         "doc#0",
		Collection: "docs",
		ParentID:   "doc",
		ChunkIndex: 0,
		Content:    "rolled back chunk",
		Revision:   1,
	}))
	require.NoError(t, tx.Rollback())

	_, err = s.Get(t.Context(), "doc#0")
	require.ErrorIs(t, err, index.ErrNotFound)

	// Replace atomically swaps chunks and tombstones removed ones.
	require.NoError(t, s.Replace(t.Context(), "docs", "doc", []index.Record{
		{ID: "doc#0", ChunkIndex: 0, Content: "alpha chunk", Revision: 1},
		{ID: "doc#1", ChunkIndex: 1, Content: "beta chunk", Revision: 1},
	}))
	require.NoError(t, s.Replace(t.Context(), "docs", "doc", []index.Record{
		{ID: "doc#0", ChunkIndex: 0, Content: "alpha chunk v2", Revision: 2},
	}))

	got0, err := s.Get(t.Context(), "doc#0")
	require.NoError(t, err)
	assert.Equal(t, "alpha chunk v2", got0.Content)
	_, err = s.Get(t.Context(), "doc#1")
	require.ErrorIs(t, err, index.ErrNotFound)
}

func TestPreRankFilters_BM25_Vector_HybridMultiModelSpace(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	ctx := t.Context()

	records := []index.Record{
		{
			ID:         "r-t1-a",
			Collection: "memories",
			Content:    "docker buildkit cache mount optimization",
			Metadata:   map[string]string{"thread": "t1", "kind": "fact"},
			Revision:   1,
		},
		{
			ID:         "r-t2-b",
			Collection: "memories",
			Content:    "docker buildkit cache mount optimization",
			Metadata:   map[string]string{"thread": "t2", "kind": "fact"},
			Revision:   1,
		},
		{
			ID:         "r-t1-c",
			Collection: "notes",
			Content:    "docker buildkit cache mount optimization",
			Metadata:   map[string]string{"thread": "t1", "kind": "note"},
			Revision:   1,
		},
	}
	for _, r := range records {
		require.NoError(t, s.Upsert(ctx, r))
	}

	// Space A: r-t2-b is closer than r-t1-a, but pre-rank filter thread=t1 + collection=memories
	// must exclude r-t2-b and r-t1-c BEFORE ranking/limit=1.
	require.NoError(t, s.UpsertVector(ctx, index.Vector{RecordID: "r-t2-b", ModelSpace: "spaceA", Values: []float64{1, 0}, Revision: 1}))
	require.NoError(t, s.UpsertVector(ctx, index.Vector{RecordID: "r-t1-a", ModelSpace: "spaceA", Values: []float64{0.8, 0.6}, Revision: 1}))
	require.NoError(t, s.UpsertVector(ctx, index.Vector{RecordID: "r-t1-c", ModelSpace: "spaceA", Values: []float64{1, 0}, Revision: 1}))

	// Space B: second embedding model space.
	require.NoError(t, s.UpsertVector(ctx, index.Vector{RecordID: "r-t1-a", ModelSpace: "spaceB", Values: []float64{0, 1}, Revision: 1}))
	require.NoError(t, s.UpsertVector(ctx, index.Vector{RecordID: "r-t2-b", ModelSpace: "spaceB", Values: []float64{0, 1}, Revision: 1}))

	filters := map[string][]string{"thread": {"t1", "t3"}}

	// 1. BM25 with special punctuation & pre-rank filters.
	bm25Res, err := s.SearchBM25(ctx, index.BM25Query{
		Text:       "buildkit-cache: optimization!",
		Collection: "memories",
		Filters:    filters,
		Limit:      1,
	})
	require.NoError(t, err)
	require.Len(t, bm25Res, 1)
	assert.Equal(t, "r-t1-a", bm25Res[0].Record.ID)
	assert.Greater(t, bm25Res[0].Score, 0.0)

	// 2. Scoped cosine vector search with pre-rank filters.
	vecRes, err := s.SearchVector(ctx, index.VectorQuery{
		ModelSpace: "spaceA",
		Embedding:  []float64{1, 0},
		Collection: "memories",
		Filters:    filters,
		Limit:      1,
	})
	require.NoError(t, err)
	require.Len(t, vecRes, 1)
	assert.Equal(t, "r-t1-a", vecRes[0].Record.ID)
	assert.InDelta(t, 0.8, vecRes[0].Score, 1e-9)

	// 3. Hybrid RRF across BM25 + spaceA + spaceB with pre-rank filters.
	hybRes, err := s.SearchHybrid(ctx, index.HybridQuery{
		Text:       "buildkit cache",
		Collection: "memories",
		Filters:    filters,
		VectorQueries: map[string][]float64{
			"spaceA": {1, 0},
			"spaceB": {0, 1},
		},
		Limit: 5,
		RRFK:  60,
	})
	require.NoError(t, err)
	require.Len(t, hybRes, 1)
	assert.Equal(t, "r-t1-a", hybRes[0].Record.ID)
	assert.Equal(t, map[string]int{"bm25": 1, "vec:spaceA": 1, "vec:spaceB": 1}, hybRes[0].Ranks)
	assert.InDelta(t, 3.0/61.0, hybRes[0].Score, 1e-12)
}

func TestNewEnsureSchemaIdempotent(t *testing.T) {
	t.Parallel()

	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	s := indexsqlite.New(db)
	require.NoError(t, s.EnsureSchema(t.Context()))
	require.NoError(t, s.EnsureSchema(t.Context()))
}

func TestSearchesFailClosedOnEmptyCollection(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	ctx := t.Context()

	require.NoError(t, s.Upsert(ctx, index.Record{
		ID:         "r1",
		Collection: "memories",
		Content:    "alpha beta",
		Revision:   1,
	}))
	require.NoError(t, s.UpsertVector(ctx, index.Vector{
		RecordID:   "r1",
		ModelSpace: "m1",
		Values:     []float64{1, 0},
		Revision:   1,
	}))

	_, err := s.SearchBM25(ctx, index.BM25Query{Text: "alpha"})
	require.ErrorIs(t, err, index.ErrEmptyCollection)

	_, err = s.SearchVector(ctx, index.VectorQuery{ModelSpace: "m1", Embedding: []float64{1, 0}})
	require.ErrorIs(t, err, index.ErrEmptyCollection)

	_, err = s.SearchHybrid(ctx, index.HybridQuery{
		Text:          "alpha",
		VectorQueries: map[string][]float64{"m1": {1, 0}},
	})
	require.ErrorIs(t, err, index.ErrEmptyCollection)
}

func TestBoundedTopKHeapAndLimits(t *testing.T) {
	t.Parallel()

	s := openTestStore(t)
	ctx := t.Context()

	// Insert 6 vectors: 2 with score 1.0 (tie-broken by ID asc), 1 with 0.8, 3 with 0.6.
	entries := []struct {
		id  string
		vec []float64
	}{
		{"id-z", []float64{1, 0}},
		{"id-a", []float64{1, 0}},
		{"id-m", []float64{0.8, 0.6}},
		{"id-b", []float64{0.6, 0.8}},
		{"id-c", []float64{0.6, 0.8}},
		{"id-d", []float64{0.6, 0.8}},
	}
	for _, e := range entries {
		require.NoError(t, s.Upsert(ctx, index.Record{
			ID:         e.id,
			Collection: "bench",
			Content:    "item " + e.id,
			Metadata:   map[string]string{"k": "v"},
			Revision:   1,
		}))
		require.NoError(t, s.UpsertVector(ctx, index.Vector{
			RecordID:   e.id,
			ModelSpace: "sp",
			Values:     e.vec,
			Revision:   1,
		}))
	}

	res, err := s.SearchVector(ctx, index.VectorQuery{
		Collection: "bench",
		ModelSpace: "sp",
		Embedding:  []float64{1, 0},
		Limit:      3,
	})
	require.NoError(t, err)
	require.Len(t, res, 3)
	assert.Equal(t, "id-a", res[0].Record.ID)
	assert.Equal(t, "id-z", res[1].Record.ID)
	assert.Equal(t, "id-m", res[2].Record.ID)
	assert.Equal(t, map[string]string{"k": "v"}, res[0].Record.Metadata)

	// Pathological long BM25 text is bounded without error.
	longText := make([]byte, 20000)
	for i := range longText {
		if i%6 == 5 {
			longText[i] = ' '
		} else {
			longText[i] = 'a'
		}
	}
	_, err = s.SearchBM25(ctx, index.BM25Query{
		Collection: "bench",
		Text:       string(longText),
		Limit:      10000,
	})
	require.NoError(t, err)
}

func BenchmarkSearchVectorTopK(b *testing.B) {
	path := filepath.Join(b.TempDir(), "bench.db")
	s, err := indexsqlite.Open(b.Context(), path)
	require.NoError(b, err)
	b.Cleanup(func() { _ = s.Close() })

	const numRecords = 2000
	const dims = 64

	tx, err := s.DB().BeginTx(b.Context(), nil)
	require.NoError(b, err)
	for i := range numRecords {
		id := "rec-" + string(rune('a'+i%26)) + "-" + string(rune('0'+i%10)) + "-" + string(rune('0'+(i/10)%10)) + "-" + string(rune('0'+(i/100)%10))
		require.NoError(b, s.UpsertTx(b.Context(), tx, index.Record{
			ID:         id,
			Collection: "memories",
			Content:    "benchmark record content",
			Metadata:   map[string]string{"thread": "t1"},
			Revision:   1,
		}))
		vec := make([]float64, dims)
		vec[0] = float64(i%100) / 100.0
		vec[1] = 1.0 - vec[0]
		require.NoError(b, s.UpsertVectorTx(b.Context(), tx, index.Vector{
			RecordID:   id,
			ModelSpace: "bench-space",
			Values:     vec,
			Revision:   1,
		}))
	}
	require.NoError(b, tx.Commit())

	query := make([]float64, dims)
	query[0] = 1.0

	b.ResetTimer()
	b.ReportAllocs()
	for b.Loop() {
		res, err := s.SearchVector(b.Context(), index.VectorQuery{
			Collection: "memories",
			ModelSpace: "bench-space",
			Embedding:  query,
			Filters:    map[string][]string{"thread": {"t1"}},
			Limit:      10,
		})
		if err != nil {
			b.Fatal(err)
		}
		if len(res) != 10 {
			b.Fatalf("expected 10 results, got %d", len(res))
		}
	}
}
