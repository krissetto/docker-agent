package sqlite

import (
	"container/heap"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/docker/docker-agent/pkg/rag/fusion"
	"github.com/docker/docker-agent/pkg/rag/index"
	"github.com/docker/docker-agent/pkg/sqliteutil"
)

const (
	defaultSearchLimit = 10
	maxSearchLimit     = 200
	maxCandidateLimit  = 500
	maxQueryTextBytes  = 8192
	maxQueryTokens     = 64
)

// Store is a SQLite-backed implementation of index.Store supporting:
//   - atomic revision fences with persisted tombstones
//   - SQLite FTS5 BM25 lexical search
//   - scoped cosine similarity search over little-endian float64 BLOBs
//   - multi-model-space RRF hybrid search
//   - pre-rank collection and metadata equality/one-of filtering
type Store struct {
	db     *sql.DB
	ownsDB bool
}

var _ index.Store = (*Store)(nil)

// Open opens (or creates) a SQLite index database at path, configures WAL and
// immediate transactions, and ensures the schema is created.
// Close() on a Store returned by Open checkpoints and closes the underlying *sql.DB.
func Open(ctx context.Context, path string) (*Store, error) {
	db, err := sqliteutil.OpenDBWithImmediateTransactions(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("open index sqlite db: %w", err)
	}
	s := &Store{db: db, ownsDB: true}
	if err := s.EnsureSchema(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// New wraps a caller-owned *sql.DB without taking ownership of its lifecycle.
// Close() on a Store returned by New is a no-op and does not close db.
// Callers should invoke EnsureSchema(ctx) before querying or writing.
func New(db *sql.DB) *Store {
	return &Store{db: db, ownsDB: false}
}

// DB returns the underlying *sql.DB.
func (s *Store) DB() *sql.DB {
	return s.db
}

// Close checkpoints and closes the database if this Store owns it (created via Open).
// For borrowed databases (created via New), Close is a no-op.
func (s *Store) Close() error {
	if !s.ownsDB || s.db == nil {
		return nil
	}
	err := sqliteutil.CheckpointAndClose(context.Background(), s.db)
	s.db = nil
	return err
}

// EnsureSchema creates the required tables, indexes, and FTS5 virtual table if absent.
func (s *Store) EnsureSchema(ctx context.Context) error {
	const schema = `
	CREATE TABLE IF NOT EXISTS rag_records (
		id TEXT PRIMARY KEY,
		collection TEXT NOT NULL DEFAULT '',
		parent_id TEXT NOT NULL DEFAULT '',
		chunk_index INTEGER NOT NULL DEFAULT 0,
		content TEXT NOT NULL DEFAULT '',
		metadata_json TEXT NOT NULL DEFAULT '{}',
		revision INTEGER NOT NULL,
		deleted INTEGER NOT NULL DEFAULT 0,
		updated_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_rag_records_collection_parent
		ON rag_records(collection, parent_id) WHERE deleted = 0;
	CREATE INDEX IF NOT EXISTS idx_rag_records_collection_live
		ON rag_records(collection, id) WHERE deleted = 0;

	CREATE TABLE IF NOT EXISTS rag_record_metadata (
		record_id TEXT NOT NULL,
		key TEXT NOT NULL,
		value TEXT NOT NULL,
		PRIMARY KEY (record_id, key),
		FOREIGN KEY (record_id) REFERENCES rag_records(id) ON DELETE CASCADE
	);
	CREATE INDEX IF NOT EXISTS idx_rag_record_metadata_kv
		ON rag_record_metadata(key, value, record_id);

	CREATE VIRTUAL TABLE IF NOT EXISTS rag_records_fts USING fts5(
		record_id UNINDEXED,
		content,
		tokenize='unicode61'
	);

	CREATE TABLE IF NOT EXISTS rag_model_spaces (
		model_space TEXT PRIMARY KEY,
		dimensions INTEGER NOT NULL
	);

	CREATE TABLE IF NOT EXISTS rag_vectors (
		record_id TEXT NOT NULL,
		model_space TEXT NOT NULL,
		revision INTEGER NOT NULL,
		dimensions INTEGER NOT NULL,
		embedding BLOB NOT NULL,
		PRIMARY KEY (record_id, model_space),
		FOREIGN KEY (record_id) REFERENCES rag_records(id) ON DELETE CASCADE
	);
	CREATE INDEX IF NOT EXISTS idx_rag_vectors_model_space
		ON rag_vectors(model_space, record_id, revision);
	`
	if _, err := s.db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("ensure index schema: %w", err)
	}
	return nil
}

// Upsert inserts or updates a record respecting revision fences.
func (s *Store) Upsert(ctx context.Context, rec index.Record) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		return s.UpsertTx(ctx, tx, rec)
	})
}

// UpsertTx inserts or updates a record within a caller-supplied transaction.
func (s *Store) UpsertTx(ctx context.Context, tx *sql.Tx, rec index.Record) error {
	if rec.ID == "" {
		return index.ErrEmptyID
	}
	if rec.Revision < 0 {
		return index.ErrInvalidRevision
	}

	parentID := rec.ParentID
	if parentID == "" {
		parentID = rec.ID
	}

	var existingRev int64
	var existingDeleted int
	err := tx.QueryRowContext(ctx,
		`SELECT revision, deleted FROM rag_records WHERE id = ?`, rec.ID,
	).Scan(&existingRev, &existingDeleted)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if rec.Revision == 0 {
			rec.Revision = 1
		}
	case err != nil:
		return fmt.Errorf("query existing record: %w", err)
	default:
		if rec.Revision == 0 {
			rec.Revision = existingRev + 1
		} else {
			if existingDeleted == 1 && rec.Revision <= existingRev {
				return index.ErrStaleRevision
			}
			if existingDeleted == 0 && rec.Revision < existingRev {
				return index.ErrStaleRevision
			}
		}
	}

	updatedAt := rec.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}

	metaJSON := "{}"
	if len(rec.Metadata) > 0 {
		b, err := json.Marshal(rec.Metadata)
		if err != nil {
			return fmt.Errorf("marshal metadata: %w", err)
		}
		metaJSON = string(b)
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO rag_records (id, collection, parent_id, chunk_index, content, metadata_json, revision, deleted, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?)
		ON CONFLICT(id) DO UPDATE SET
			collection    = excluded.collection,
			parent_id     = excluded.parent_id,
			chunk_index   = excluded.chunk_index,
			content       = excluded.content,
			metadata_json = excluded.metadata_json,
			revision      = excluded.revision,
			deleted       = 0,
			updated_at    = excluded.updated_at
	`, rec.ID, rec.Collection, parentID, rec.ChunkIndex, rec.Content, metaJSON, rec.Revision, updatedAt.UnixNano())
	if err != nil {
		return fmt.Errorf("upsert record: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM rag_record_metadata WHERE record_id = ?`, rec.ID); err != nil {
		return fmt.Errorf("clear record metadata: %w", err)
	}
	if len(rec.Metadata) > 0 {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO rag_record_metadata (record_id, key, value) VALUES (?, ?, ?)`)
		if err != nil {
			return fmt.Errorf("prepare metadata insert: %w", err)
		}
		defer stmt.Close()
		for _, k := range slices.Sorted(maps.Keys(rec.Metadata)) {
			if _, err := stmt.ExecContext(ctx, rec.ID, k, rec.Metadata[k]); err != nil {
				return fmt.Errorf("insert metadata key %q: %w", k, err)
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM rag_records_fts WHERE record_id = ?`, rec.ID); err != nil {
		return fmt.Errorf("clear fts row: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO rag_records_fts (record_id, content) VALUES (?, ?)`, rec.ID, rec.Content); err != nil {
		return fmt.Errorf("insert fts row: %w", err)
	}

	// Evict vectors bound to older revisions of this record.
	if _, err := tx.ExecContext(ctx, `DELETE FROM rag_vectors WHERE record_id = ? AND revision < ?`, rec.ID, rec.Revision); err != nil {
		return fmt.Errorf("evict stale vectors: %w", err)
	}

	return nil
}

// Get retrieves a live (non-tombstoned) record by ID.
func (s *Store) Get(ctx context.Context, id string) (index.Record, error) {
	if id == "" {
		return index.Record{}, index.ErrEmptyID
	}

	var rec index.Record
	var metaJSON string
	var updatedNanos int64
	err := s.db.QueryRowContext(ctx, `
		SELECT id, collection, parent_id, chunk_index, content, metadata_json, revision, updated_at
		FROM rag_records
		WHERE id = ? AND deleted = 0
	`, id).Scan(&rec.ID, &rec.Collection, &rec.ParentID, &rec.ChunkIndex, &rec.Content, &metaJSON, &rec.Revision, &updatedNanos)
	if errors.Is(err, sql.ErrNoRows) {
		return index.Record{}, index.ErrNotFound
	}
	if err != nil {
		return index.Record{}, fmt.Errorf("get record: %w", err)
	}
	if err := decodeRecordExtras(&rec, metaJSON, updatedNanos); err != nil {
		return index.Record{}, err
	}
	return rec, nil
}

// Delete tombstones a record at its next monotonic revision.
func (s *Store) Delete(ctx context.Context, id string) error {
	if id == "" {
		return index.ErrEmptyID
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		var existingRev int64
		err := tx.QueryRowContext(ctx, `SELECT revision FROM rag_records WHERE id = ?`, id).Scan(&existingRev)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("query revision for delete: %w", err)
		}
		return s.DeleteAtTx(ctx, tx, id, existingRev+1)
	})
}

// DeleteAt persists a revision-fenced tombstone for id.
func (s *Store) DeleteAt(ctx context.Context, id string, revision int64) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		return s.DeleteAtTx(ctx, tx, id, revision)
	})
}

// DeleteAtTx persists a revision-fenced tombstone for id within tx.
func (s *Store) DeleteAtTx(ctx context.Context, tx *sql.Tx, id string, revision int64) error {
	if id == "" {
		return index.ErrEmptyID
	}
	if revision <= 0 {
		return index.ErrInvalidRevision
	}

	var existingRev int64
	err := tx.QueryRowContext(ctx, `SELECT revision FROM rag_records WHERE id = ?`, id).Scan(&existingRev)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("query existing revision: %w", err)
	}
	if err == nil && existingRev > revision {
		return index.ErrStaleRevision
	}

	now := time.Now().UTC().UnixNano()
	_, err = tx.ExecContext(ctx, `
		INSERT INTO rag_records (id, collection, parent_id, chunk_index, content, metadata_json, revision, deleted, updated_at)
		VALUES (?, '', '', 0, '', '{}', ?, 1, ?)
		ON CONFLICT(id) DO UPDATE SET
			content       = '',
			metadata_json = '{}',
			revision      = excluded.revision,
			deleted       = 1,
			updated_at    = excluded.updated_at
	`, id, revision, now)
	if err != nil {
		return fmt.Errorf("persist tombstone: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM rag_record_metadata WHERE record_id = ?`, id); err != nil {
		return fmt.Errorf("delete metadata on tombstone: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM rag_records_fts WHERE record_id = ?`, id); err != nil {
		return fmt.Errorf("delete fts on tombstone: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM rag_vectors WHERE record_id = ?`, id); err != nil {
		return fmt.Errorf("delete vectors on tombstone: %w", err)
	}
	return nil
}

// Replace atomically replaces all chunks/records belonging to (collection, parentID).
func (s *Store) Replace(ctx context.Context, collection, parentID string, recs []index.Record) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		return s.ReplaceTx(ctx, tx, collection, parentID, recs)
	})
}

// ReplaceTx atomically replaces all chunks/records belonging to (collection, parentID) within tx.
// Existing live records in (collection, parentID) absent from recs are tombstoned.
func (s *Store) ReplaceTx(ctx context.Context, tx *sql.Tx, collection, parentID string, recs []index.Record) error {
	if parentID == "" {
		return index.ErrEmptyID
	}

	keep := make(map[string]struct{}, len(recs))
	var maxRev int64
	for i := range recs {
		if recs[i].ID == "" {
			return index.ErrEmptyID
		}
		if recs[i].Revision < 0 {
			return index.ErrInvalidRevision
		}
		if recs[i].Collection == "" {
			recs[i].Collection = collection
		}
		if recs[i].ParentID == "" {
			recs[i].ParentID = parentID
		}
		keep[recs[i].ID] = struct{}{}
		if recs[i].Revision > maxRev {
			maxRev = recs[i].Revision
		}
	}

	toDelete, err := listStaleParentRecords(ctx, tx, collection, parentID, keep)
	if err != nil {
		return err
	}

	for _, sr := range toDelete {
		tombRev := max(sr.rev+1, maxRev)
		if tombRev <= 0 {
			tombRev = 1
		}
		if err := s.DeleteAtTx(ctx, tx, sr.id, tombRev); err != nil {
			return err
		}
	}

	for _, rec := range recs {
		if err := s.UpsertTx(ctx, tx, rec); err != nil {
			return err
		}
	}
	return nil
}

// UpsertVector stores an embedding vector bound to a record revision and model space.
func (s *Store) UpsertVector(ctx context.Context, vec index.Vector) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		return s.UpsertVectorTx(ctx, tx, vec)
	})
}

// UpsertVectorTx stores an embedding vector within tx, enforcing record existence,
// revision fencing, and model-space dimension consistency.
func (s *Store) UpsertVectorTx(ctx context.Context, tx *sql.Tx, vec index.Vector) error {
	if vec.RecordID == "" {
		return index.ErrEmptyID
	}
	if vec.ModelSpace == "" {
		return index.ErrEmptyModelSpace
	}
	if len(vec.Values) == 0 {
		return index.ErrEmptyVector
	}
	if vec.Revision < 0 {
		return index.ErrInvalidRevision
	}

	var recRev int64
	var recDeleted int
	err := tx.QueryRowContext(ctx,
		`SELECT revision, deleted FROM rag_records WHERE id = ?`, vec.RecordID,
	).Scan(&recRev, &recDeleted)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return index.ErrNotFound
	case err != nil:
		return fmt.Errorf("query record for vector: %w", err)
	case recDeleted == 1:
		if vec.Revision > 0 && vec.Revision <= recRev {
			return index.ErrStaleRevision
		}
		return index.ErrNotFound
	}

	targetRev := vec.Revision
	if targetRev == 0 {
		targetRev = recRev
	} else if targetRev != recRev {
		return index.ErrStaleRevision
	}

	dims := len(vec.Values)
	var spaceDims int
	err = tx.QueryRowContext(ctx,
		`SELECT dimensions FROM rag_model_spaces WHERE model_space = ?`, vec.ModelSpace,
	).Scan(&spaceDims)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO rag_model_spaces (model_space, dimensions) VALUES (?, ?)`,
			vec.ModelSpace, dims,
		); err != nil {
			return fmt.Errorf("register model space: %w", err)
		}
	case err != nil:
		return fmt.Errorf("query model space: %w", err)
	case spaceDims != dims:
		return fmt.Errorf("%w: model space %q expects %d dimensions, got %d",
			index.ErrDimensionMismatch, vec.ModelSpace, spaceDims, dims)
	}

	blob := encodeFloat64s(vec.Values)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO rag_vectors (record_id, model_space, revision, dimensions, embedding)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(record_id, model_space) DO UPDATE SET
			revision   = excluded.revision,
			dimensions = excluded.dimensions,
			embedding  = excluded.embedding
	`, vec.RecordID, vec.ModelSpace, targetRev, dims, blob)
	if err != nil {
		return fmt.Errorf("upsert vector: %w", err)
	}
	return nil
}

// DeleteVectorsByRecord removes all vectors for a given record ID.
func (s *Store) DeleteVectorsByRecord(ctx context.Context, recordID string) error {
	if recordID == "" {
		return index.ErrEmptyID
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM rag_vectors WHERE record_id = ?`, recordID)
	return err
}

// DeleteVectorsByModelSpace removes all vectors and dimension registration for a model space.
func (s *Store) DeleteVectorsByModelSpace(ctx context.Context, modelSpace string) error {
	if modelSpace == "" {
		return index.ErrEmptyModelSpace
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM rag_vectors WHERE model_space = ?`, modelSpace); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM rag_model_spaces WHERE model_space = ?`, modelSpace)
		return err
	})
}

// SearchBM25 performs FTS5 BM25 lexical search with pre-rank collection and metadata filters.
func (s *Store) SearchBM25(ctx context.Context, q index.BM25Query) ([]index.SearchResult, error) {
	if strings.TrimSpace(q.Collection) == "" {
		return nil, index.ErrEmptyCollection
	}
	ftsQuery := buildFTS5Query(q.Text)
	if ftsQuery == "" {
		return nil, nil
	}

	limit := clampLimit(q.Limit, defaultSearchLimit, maxSearchLimit)

	var conditions []string
	var args []any

	conditions = append(conditions, "rag_records_fts MATCH ?", "r.deleted = 0")
	args = append(args, ftsQuery)

	filterSQL, filterArgs := buildFilterClauses(q.Collection, q.Filters)
	conditions = append(conditions, filterSQL...)
	args = append(args, filterArgs...)

	// Fetch ordered by bm25 ASC (FTS5 bm25() returns negative scores; lower is better).
	// Apply threshold in Go or SQL; we apply in Go for exact float64 comparison parity.
	query := fmt.Sprintf( //nolint:gosec // conditions are internal SQL fragments; values are bound
		`
		SELECT r.id, r.collection, r.parent_id, r.chunk_index, r.content, r.metadata_json, r.revision, r.updated_at,
		       -bm25(rag_records_fts) AS score
		FROM rag_records_fts
		JOIN rag_records r ON r.id = rag_records_fts.record_id
		WHERE %s
		ORDER BY bm25(rag_records_fts) ASC, r.id ASC
		LIMIT ?
	`, strings.Join(conditions, " AND "))
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("search bm25: %w", err)
	}
	defer rows.Close()

	var results []index.SearchResult
	for rows.Next() {
		var rec index.Record
		var metaJSON string
		var updatedNanos int64
		var score float64
		if err := rows.Scan(
			&rec.ID, &rec.Collection, &rec.ParentID, &rec.ChunkIndex,
			&rec.Content, &metaJSON, &rec.Revision, &updatedNanos, &score,
		); err != nil {
			return nil, fmt.Errorf("scan bm25 row: %w", err)
		}
		if err := decodeRecordExtras(&rec, metaJSON, updatedNanos); err != nil {
			return nil, err
		}
		if score >= q.Threshold {
			results = append(results, index.SearchResult{
				Record: rec,
				Score:  score,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate bm25 rows: %w", err)
	}
	return results, nil
}

// SearchVector performs scoped cosine similarity search within a single model space
// with pre-rank collection and metadata filters.
func (s *Store) SearchVector(ctx context.Context, q index.VectorQuery) ([]index.SearchResult, error) {
	if strings.TrimSpace(q.Collection) == "" {
		return nil, index.ErrEmptyCollection
	}
	if q.ModelSpace == "" {
		return nil, index.ErrEmptyModelSpace
	}
	if len(q.Embedding) == 0 {
		return nil, index.ErrEmptyVector
	}

	var spaceDims int
	err := s.db.QueryRowContext(ctx,
		`SELECT dimensions FROM rag_model_spaces WHERE model_space = ?`, q.ModelSpace,
	).Scan(&spaceDims)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("query model space: %w", err)
	case spaceDims != len(q.Embedding):
		return nil, fmt.Errorf("%w: model space %q expects %d dimensions, got %d",
			index.ErrDimensionMismatch, q.ModelSpace, spaceDims, len(q.Embedding))
	}

	limit := clampLimit(q.Limit, defaultSearchLimit, maxSearchLimit)

	conditions := []string{
		"r.deleted = 0",
		"v.model_space = ?",
		"v.revision = r.revision",
	}
	args := []any{q.ModelSpace}

	filterSQL, filterArgs := buildFilterClauses(q.Collection, q.Filters)
	conditions = append(conditions, filterSQL...)
	args = append(args, filterArgs...)

	query := fmt.Sprintf( //nolint:gosec // conditions are internal SQL fragments; values are bound
		`
		SELECT r.id, r.collection, r.parent_id, r.chunk_index, r.content, r.metadata_json, r.revision, r.updated_at,
		       v.embedding
		FROM rag_vectors v
		JOIN rag_records r ON r.id = v.record_id
		WHERE %s
	`, strings.Join(conditions, " AND "))

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("search vector: %w", err)
	}
	defer rows.Close()

	h := make(vectorTopKHeap, 0, min(limit, 64))
	for rows.Next() {
		var rec index.Record
		var metaJSON string
		var updatedNanos int64
		var blob []byte
		if err := rows.Scan(
			&rec.ID, &rec.Collection, &rec.ParentID, &rec.ChunkIndex,
			&rec.Content, &metaJSON, &rec.Revision, &updatedNanos, &blob,
		); err != nil {
			return nil, fmt.Errorf("scan vector row: %w", err)
		}
		sim, err := cosineSimilarityBlob(q.Embedding, blob)
		if err != nil {
			return nil, fmt.Errorf("decode vector for %q: %w", rec.ID, err)
		}
		if sim < q.Threshold {
			continue
		}
		cand := vectorCandidate{
			record:       rec,
			metaJSON:     metaJSON,
			updatedNanos: updatedNanos,
			score:        sim,
		}
		if len(h) < limit {
			heap.Push(&h, cand)
		} else if candidateBetter(cand, h[0]) {
			h[0] = cand
			heap.Fix(&h, 0)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate vector rows: %w", err)
	}

	if len(h) == 0 {
		return nil, nil
	}

	results := make([]index.SearchResult, len(h))
	for i := len(h) - 1; i >= 0; i-- {
		cand := heap.Pop(&h).(vectorCandidate)
		if err := decodeRecordExtras(&cand.record, cand.metaJSON, cand.updatedNanos); err != nil {
			return nil, err
		}
		results[i] = index.SearchResult{
			Record: cand.record,
			Score:  cand.score,
		}
	}
	return results, nil
}

// SearchHybrid combines optional BM25 and one or more model-space vector searches
// using keyed Reciprocal Rank Fusion (RRF).
func (s *Store) SearchHybrid(ctx context.Context, q index.HybridQuery) ([]index.SearchResult, error) {
	if strings.TrimSpace(q.Collection) == "" {
		return nil, index.ErrEmptyCollection
	}
	limit := clampLimit(q.Limit, defaultSearchLimit, maxSearchLimit)
	candLimit := clampLimit(q.CandidateLimit, max(limit*3, 20), maxCandidateLimit)

	legs := make(map[string][]index.SearchResult)

	if strings.TrimSpace(q.Text) != "" {
		bm25Res, err := s.SearchBM25(ctx, index.BM25Query{
			Text:       q.Text,
			Collection: q.Collection,
			Filters:    q.Filters,
			Limit:      candLimit,
			Threshold:  q.BM25Threshold,
		})
		if err != nil {
			return nil, err
		}
		if len(bm25Res) > 0 {
			legs["bm25"] = bm25Res
		}
	}

	for _, modelSpace := range slices.Sorted(maps.Keys(q.VectorQueries)) {
		emb := q.VectorQueries[modelSpace]
		vecRes, err := s.SearchVector(ctx, index.VectorQuery{
			ModelSpace: modelSpace,
			Embedding:  emb,
			Collection: q.Collection,
			Filters:    q.Filters,
			Limit:      candLimit,
			Threshold:  q.VectorThreshold,
		})
		if err != nil {
			return nil, err
		}
		if len(vecRes) > 0 {
			legs["vec:"+modelSpace] = vecRes
		}
	}

	if len(legs) == 0 {
		return nil, nil
	}

	fused := fusion.FuseKeyedRRF(legs, func(r index.SearchResult) string {
		return r.Record.ID
	}, q.RRFK)

	if len(fused) > limit {
		fused = fused[:limit]
	}

	out := make([]index.SearchResult, len(fused))
	for i, f := range fused {
		out[i] = index.SearchResult{
			Record: f.Item.Record,
			Score:  f.Score,
			Ranks:  f.Ranks,
		}
	}
	return out, nil
}

func (s *Store) withTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit tx: %w", err)
	}
	return nil
}

func buildFilterClauses(collection string, filters map[string][]string) ([]string, []any) {
	var clauses []string
	var args []any

	if collection != "" {
		clauses = append(clauses, "r.collection = ?")
		args = append(args, collection)
	}

	for _, key := range slices.Sorted(maps.Keys(filters)) {
		vals := filters[key]
		if len(vals) == 0 {
			continue
		}
		placeholders := strings.Repeat("?,", len(vals))
		placeholders = placeholders[:len(placeholders)-1]
		clauses = append(clauses, fmt.Sprintf(
			"EXISTS (SELECT 1 FROM rag_record_metadata m WHERE m.record_id = r.id AND m.key = ? AND m.value IN (%s))",
			placeholders,
		))
		args = append(args, key)
		for _, v := range vals {
			args = append(args, v)
		}
	}
	return clauses, args
}

func buildFTS5Query(raw string) string {
	if len(raw) > maxQueryTextBytes {
		raw = strings.ToValidUTF8(raw[:maxQueryTextBytes], "")
	}
	tokens := strings.FieldsFunc(raw, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	})
	if len(tokens) == 0 {
		return ""
	}
	if len(tokens) > maxQueryTokens {
		tokens = tokens[:maxQueryTokens]
	}
	quoted := make([]string, len(tokens))
	for i, tok := range tokens {
		quoted[i] = `"` + strings.ReplaceAll(tok, `"`, `""`) + `"`
	}
	return strings.Join(quoted, " OR ")
}

func decodeRecordExtras(rec *index.Record, metaJSON string, updatedNanos int64) error {
	if metaJSON != "" && metaJSON != "{}" {
		if err := json.Unmarshal([]byte(metaJSON), &rec.Metadata); err != nil {
			return fmt.Errorf("unmarshal metadata: %w", err)
		}
	}
	if updatedNanos > 0 {
		rec.UpdatedAt = time.Unix(0, updatedNanos).UTC()
	}
	return nil
}

func encodeFloat64s(vals []float64) []byte {
	buf := make([]byte, 8*len(vals))
	for i, v := range vals {
		binary.LittleEndian.PutUint64(buf[i*8:], math.Float64bits(v))
	}
	return buf
}

func clampLimit(requested, fallback, hardMax int) int {
	if requested <= 0 {
		return min(fallback, hardMax)
	}
	return min(requested, hardMax)
}

type vectorCandidate struct {
	record       index.Record
	metaJSON     string
	updatedNanos int64
	score        float64
}

func candidateBetter(a, b vectorCandidate) bool {
	if a.score != b.score {
		return a.score > b.score
	}
	return a.record.ID < b.record.ID
}

// vectorTopKHeap is a min-heap where index 0 is the weakest candidate
// (lowest score, or largest ID on score tie) so it can be evicted in O(log K).
type vectorTopKHeap []vectorCandidate

func (h *vectorTopKHeap) Len() int { return len(*h) }
func (h *vectorTopKHeap) Less(i, j int) bool {
	return candidateBetter((*h)[j], (*h)[i])
}
func (h *vectorTopKHeap) Swap(i, j int) { (*h)[i], (*h)[j] = (*h)[j], (*h)[i] }
func (h *vectorTopKHeap) Push(x any)    { *h = append(*h, x.(vectorCandidate)) }
func (h *vectorTopKHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

func cosineSimilarityBlob(query []float64, blob []byte) (float64, error) {
	if len(blob)%8 != 0 {
		return 0, fmt.Errorf("invalid vector blob length %d", len(blob))
	}
	dims := len(blob) / 8
	if dims != len(query) {
		return 0, fmt.Errorf("%w: query has %d dimensions, stored vector has %d",
			index.ErrDimensionMismatch, len(query), dims)
	}
	var dot, normA, normB float64
	for i, qa := range query {
		vb := math.Float64frombits(binary.LittleEndian.Uint64(blob[i*8:]))
		dot += qa * vb
		normA += qa * qa
		normB += vb * vb
	}
	if normA == 0 || normB == 0 {
		return 0, nil
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB)), nil
}

type staleParentRecord struct {
	id  string
	rev int64
}

func listStaleParentRecords(ctx context.Context, tx *sql.Tx, collection, parentID string, keep map[string]struct{}) ([]staleParentRecord, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, revision FROM rag_records
		WHERE collection = ? AND parent_id = ? AND deleted = 0
	`, collection, parentID)
	if err != nil {
		return nil, fmt.Errorf("list existing parent records: %w", err)
	}
	defer rows.Close()

	var toDelete []staleParentRecord
	for rows.Next() {
		var sr staleParentRecord
		if err := rows.Scan(&sr.id, &sr.rev); err != nil {
			return nil, fmt.Errorf("scan existing parent record: %w", err)
		}
		if _, ok := keep[sr.id]; !ok {
			toDelete = append(toDelete, sr)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate existing parent records: %w", err)
	}
	return toDelete, nil
}
