package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker-agent/pkg/memory"
	"github.com/docker/docker-agent/pkg/memory/database"
	"github.com/docker/docker-agent/pkg/rag/index"
	ragindexsqlite "github.com/docker/docker-agent/pkg/rag/index/sqlite"
	"github.com/docker/docker-agent/pkg/sqliteutil"
)

const recallSchemaSQL = `
CREATE TABLE IF NOT EXISTS memory_facts (
	scope TEXT NOT NULL,
	key TEXT NOT NULL,
	id TEXT NOT NULL,
	text TEXT NOT NULL,
	category TEXT NOT NULL DEFAULT '',
	tier TEXT NOT NULL,
	revision INTEGER NOT NULL,
	last_request_id TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (scope, key)
);
CREATE INDEX IF NOT EXISTS idx_memory_facts_scope_tier
	ON memory_facts(scope, tier, updated_at DESC);

CREATE TABLE IF NOT EXISTS memory_fact_receipts (
	scope TEXT NOT NULL,
	request_id TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	PRIMARY KEY (scope, request_id)
);

CREATE TABLE IF NOT EXISTS memory_chat_messages (
	scope TEXT NOT NULL,
	thread_id TEXT NOT NULL,
	message_id TEXT NOT NULL,
	id TEXT NOT NULL,
	role TEXT NOT NULL DEFAULT '',
	content TEXT NOT NULL DEFAULT '',
	metadata_json TEXT NOT NULL DEFAULT '{}',
	revision INTEGER NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (scope, thread_id, message_id)
);
CREATE INDEX IF NOT EXISTS idx_memory_chat_scope_thread
	ON memory_chat_messages(scope, thread_id);

CREATE TABLE IF NOT EXISTS memory_chat_thread_fences (
	scope TEXT NOT NULL,
	thread_id TEXT NOT NULL,
	fence_revision INTEGER NOT NULL,
	fenced_at INTEGER NOT NULL,
	PRIMARY KEY (scope, thread_id)
);
`

// RecallStore implements memory.Store backed by SQLite and pkg/rag/index/sqlite.
// The underlying database file is opened lazily on first use.
type RecallStore struct {
	path     string
	lockPath string

	mu  sync.Mutex
	db  *sql.DB
	idx *ragindexsqlite.Store
}

// NewRecallStore returns a lazy SQLite-backed memory.Store for path.
func NewRecallStore(path string) (memory.Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("%w: database path is required", memory.ErrInvalidArgument)
	}
	return &RecallStore{
		path:     path,
		lockPath: database.LockPathForDatabase(path),
	}, nil
}

func (s *RecallStore) ensureDB(ctx context.Context) (*sql.DB, *ragindexsqlite.Store, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		return s.db, s.idx, nil
	}

	// Ensure parent directories exist before acquiring the file lock.
	if err := os.MkdirAll(filepath.Dir(s.lockPath), 0o700); err != nil {
		return nil, nil, fmt.Errorf("create lock parent dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return nil, nil, fmt.Errorf("create db parent dir: %w", err)
	}

	lock := database.NewFileLock(s.lockPath)
	if err := lock.Lock(ctx); err != nil {
		return nil, nil, err
	}
	defer func() { _ = lock.Unlock() }()

	db, err := sqliteutil.OpenDB(ctx, s.path)
	if err != nil {
		return nil, nil, err
	}

	idx := ragindexsqlite.New(db)
	if err := idx.EnsureSchema(ctx); err != nil {
		_ = db.Close()
		return nil, nil, fmt.Errorf("memory recall index schema: %w", err)
	}

	if _, err := db.ExecContext(ctx, recallSchemaSQL); err != nil {
		_ = db.Close()
		return nil, nil, fmt.Errorf("memory recall schema: %w", err)
	}

	s.db = db
	s.idx = idx
	return db, idx, nil
}

func (s *RecallStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	err := sqliteutil.CheckpointAndClose(context.Background(), s.db)
	s.db = nil
	s.idx = nil
	return err
}

func (s *RecallStore) Context(ctx context.Context, scope string, limit int) ([]memory.Fact, error) {
	if err := memory.ValidateScope(scope); err != nil {
		return nil, err
	}
	if limit < 0 {
		return nil, fmt.Errorf("%w: limit must be >= 0", memory.ErrInvalidArgument)
	}
	return s.ListFacts(ctx, scope, memory.ListFactsOptions{
		Tier:  memory.TierContext,
		Limit: limit,
	})
}

func (s *RecallStore) ApplyFacts(ctx context.Context, scope, requestID string, changes []memory.FactChange) error {
	if err := memory.ValidateScope(scope); err != nil {
		return err
	}
	if strings.TrimSpace(requestID) == "" {
		return fmt.Errorf("%w: request_id is required", memory.ErrInvalidArgument)
	}
	for i, ch := range changes {
		if err := ch.Validate(); err != nil {
			return fmt.Errorf("change[%d]: %w", i, err)
		}
	}

	db, idx, err := s.ensureDB(ctx)
	if err != nil {
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Exactly-once receipt check inside the same transaction.
	var existingReceipt int
	err = tx.QueryRowContext(ctx,
		`SELECT 1 FROM memory_fact_receipts WHERE scope = ? AND request_id = ?`,
		scope, requestID,
	).Scan(&existingReceipt)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	now := time.Now().UTC()
	nowNanos := now.UnixNano()
	collection := memory.CollectionName(scope, memory.KindFact)

	for _, ch := range changes {
		var curRev int64
		var createdAt int64
		exists := true
		err := tx.QueryRowContext(ctx,
			`SELECT revision, created_at FROM memory_facts WHERE scope = ? AND key = ?`,
			scope, ch.Key,
		).Scan(&curRev, &createdAt)
		if errors.Is(err, sql.ErrNoRows) {
			exists = false
			curRev = 0
			createdAt = nowNanos
		} else if err != nil {
			return err
		}

		if ch.ExpectedRevision != nil && *ch.ExpectedRevision != curRev {
			return fmt.Errorf("%w: key %q expected revision %d, got %d",
				memory.ErrConflict, ch.Key, *ch.ExpectedRevision, curRev)
		}

		recID := memory.FactRecordID(scope, ch.Key)
		switch ch.Op.EffectiveOp() {
		case memory.FactOpUpsert:
			nextRev := curRev + 1
			_, err = tx.ExecContext(ctx, `
				INSERT INTO memory_facts (scope, key, id, text, category, tier, revision, last_request_id, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(scope, key) DO UPDATE SET
					id = excluded.id,
					text = excluded.text,
					category = excluded.category,
					tier = excluded.tier,
					revision = excluded.revision,
					last_request_id = excluded.last_request_id,
					updated_at = excluded.updated_at
			`, scope, ch.Key, recID, ch.Text, ch.Category, string(ch.Tier), nextRev, requestID, createdAt, nowNanos)
			if err != nil {
				return err
			}

			meta := map[string]string{
				"kind":       memory.KindFact,
				"key":        ch.Key,
				"category":   ch.Category,
				"tier":       string(ch.Tier),
				"request_id": requestID,
			}
			if err := idx.UpsertTx(ctx, tx, index.Record{
				ID:         recID,
				Collection: collection,
				ParentID:   recID,
				Content:    ch.Text,
				Metadata:   meta,
				Revision:   nextRev,
				UpdatedAt:  now,
			}); err != nil {
				return err
			}

		case memory.FactOpDelete:
			if !exists {
				continue
			}
			nextRev := curRev + 1
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM memory_facts WHERE scope = ? AND key = ?`,
				scope, ch.Key,
			); err != nil {
				return err
			}
			if err := idx.DeleteAtTx(ctx, tx, recID, nextRev); err != nil && !errors.Is(err, index.ErrNotFound) {
				return err
			}
		}
	}

	// Always persist the request receipt, including for empty/no-op batches.
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_fact_receipts (scope, request_id, created_at) VALUES (?, ?, ?)`,
		scope, requestID, nowNanos,
	); err != nil {
		return err
	}

	return tx.Commit()
}

func (s *RecallStore) GetFact(ctx context.Context, scope, key string) (memory.Fact, error) {
	if err := memory.ValidateScope(scope); err != nil {
		return memory.Fact{}, err
	}
	if strings.TrimSpace(key) == "" {
		return memory.Fact{}, fmt.Errorf("%w: fact key is required", memory.ErrInvalidArgument)
	}

	db, _, err := s.ensureDB(ctx)
	if err != nil {
		return memory.Fact{}, err
	}

	var f memory.Fact
	var tierStr string
	var createdNanos, updatedNanos int64
	err = db.QueryRowContext(ctx, `
		SELECT id, key, text, category, tier, revision, last_request_id, created_at, updated_at
		FROM memory_facts
		WHERE scope = ? AND key = ?
	`, scope, key).Scan(&f.ID, &f.Key, &f.Text, &f.Category, &tierStr, &f.Revision, &f.SourceRequestID, &createdNanos, &updatedNanos)
	if errors.Is(err, sql.ErrNoRows) {
		return memory.Fact{}, memory.ErrNotFound
	}
	if err != nil {
		return memory.Fact{}, err
	}
	f.Tier = memory.Tier(tierStr)
	f.CreatedAt = time.Unix(0, createdNanos).UTC()
	f.UpdatedAt = time.Unix(0, updatedNanos).UTC()
	return f, nil
}

func (s *RecallStore) ListFacts(ctx context.Context, scope string, opts memory.ListFactsOptions) ([]memory.Fact, error) {
	if err := memory.ValidateScope(scope); err != nil {
		return nil, err
	}
	if opts.Tier != "" && !opts.Tier.Valid() {
		return nil, fmt.Errorf("%w: invalid tier %q", memory.ErrInvalidArgument, opts.Tier)
	}
	if opts.Limit < 0 {
		return nil, fmt.Errorf("%w: limit must be >= 0", memory.ErrInvalidArgument)
	}

	db, _, err := s.ensureDB(ctx)
	if err != nil {
		return nil, err
	}

	query := `SELECT id, key, text, category, tier, revision, last_request_id, created_at, updated_at FROM memory_facts WHERE scope = ?`
	args := []any{scope}
	if opts.Tier != "" {
		query += ` AND tier = ?`
		args = append(args, string(opts.Tier))
	}
	if opts.Category != "" {
		query += ` AND category = ?`
		args = append(args, opts.Category)
	}
	query += ` ORDER BY updated_at DESC, key ASC`
	if opts.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, opts.Limit)
	}

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var facts []memory.Fact
	for rows.Next() {
		var f memory.Fact
		var tierStr string
		var createdNanos, updatedNanos int64
		if err := rows.Scan(&f.ID, &f.Key, &f.Text, &f.Category, &tierStr, &f.Revision, &f.SourceRequestID, &createdNanos, &updatedNanos); err != nil {
			return nil, err
		}
		f.Tier = memory.Tier(tierStr)
		f.CreatedAt = time.Unix(0, createdNanos).UTC()
		f.UpdatedAt = time.Unix(0, updatedNanos).UTC()
		facts = append(facts, f)
	}
	return facts, rows.Err()
}

func (s *RecallStore) UpsertChat(ctx context.Context, msg memory.ChatMessage) error {
	if err := msg.Validate(); err != nil {
		return err
	}
	if msg.Revision < 0 {
		return fmt.Errorf("%w: revision must be >= 0", memory.ErrInvalidArgument)
	}

	db, idx, err := s.ensureDB(ctx)
	if err != nil {
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Reject stale writes to a durably forgotten thread.
	var fenceRev int64
	err = tx.QueryRowContext(ctx,
		`SELECT fence_revision FROM memory_chat_thread_fences WHERE scope = ? AND thread_id = ?`,
		msg.Scope, msg.ThreadID,
	).Scan(&fenceRev)
	if err == nil {
		return fmt.Errorf("%w: thread %q is forgotten (fence revision %d)", memory.ErrConflict, msg.ThreadID, fenceRev)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	metaJSON, err := marshalMetadata(msg.Metadata)
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	nowNanos := now.UnixNano()

	var curRev int64
	var curRole, curContent, curMetaJSON string
	var createdNanos int64
	exists := true
	err = tx.QueryRowContext(ctx, `
		SELECT revision, role, content, metadata_json, created_at
		FROM memory_chat_messages
		WHERE scope = ? AND thread_id = ? AND message_id = ?
	`, msg.Scope, msg.ThreadID, msg.MessageID).Scan(&curRev, &curRole, &curContent, &curMetaJSON, &createdNanos)
	if errors.Is(err, sql.ErrNoRows) {
		exists = false
		curRev = 0
		if !msg.CreatedAt.IsZero() {
			createdNanos = msg.CreatedAt.UTC().UnixNano()
		} else {
			createdNanos = nowNanos
		}
	} else if err != nil {
		return err
	}

	samePayload := exists && curRole == msg.Role && curContent == msg.Content && curMetaJSON == metaJSON

	var nextRev int64
	if msg.Revision > 0 {
		switch {
		case msg.Revision < curRev:
			return fmt.Errorf("%w: chat message revision %d is stale (current %d)", memory.ErrConflict, msg.Revision, curRev)
		case msg.Revision == curRev && exists:
			if samePayload {
				return nil
			}
			return fmt.Errorf("%w: chat message revision %d conflicts with existing payload", memory.ErrConflict, msg.Revision)
		default:
			nextRev = msg.Revision
		}
	} else {
		if samePayload {
			return nil
		}
		nextRev = curRev + 1
	}

	recID := memory.ChatRecordID(msg.Scope, msg.ThreadID, msg.MessageID)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO memory_chat_messages (scope, thread_id, message_id, id, role, content, metadata_json, revision, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(scope, thread_id, message_id) DO UPDATE SET
			id = excluded.id,
			role = excluded.role,
			content = excluded.content,
			metadata_json = excluded.metadata_json,
			revision = excluded.revision,
			updated_at = excluded.updated_at
	`, msg.Scope, msg.ThreadID, msg.MessageID, recID, msg.Role, msg.Content, metaJSON, nextRev, createdNanos, nowNanos)
	if err != nil {
		return err
	}

	if err := idx.ReplaceTx(ctx, tx, memory.CollectionName(msg.Scope, memory.KindChat), recID, buildChatIndexRecords(msg, recID, nextRev, now)); err != nil {
		if errors.Is(err, index.ErrStaleRevision) {
			return fmt.Errorf("%w: %w", memory.ErrConflict, err)
		}
		return err
	}

	return tx.Commit()
}

func (s *RecallStore) EditChat(ctx context.Context, msg memory.ChatMessage) error {
	if err := msg.Validate(); err != nil {
		return err
	}
	if msg.Revision < 0 {
		return fmt.Errorf("%w: revision must be >= 0", memory.ErrInvalidArgument)
	}
	if msg.Revision > 0 {
		return s.UpsertChat(ctx, msg)
	}

	db, idx, err := s.ensureDB(ctx)
	if err != nil {
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var fenceRev int64
	err = tx.QueryRowContext(ctx,
		`SELECT fence_revision FROM memory_chat_thread_fences WHERE scope = ? AND thread_id = ?`,
		msg.Scope, msg.ThreadID,
	).Scan(&fenceRev)
	if err == nil {
		return fmt.Errorf("%w: thread %q is forgotten (fence revision %d)", memory.ErrConflict, msg.ThreadID, fenceRev)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	var curRev int64
	var curRole string
	err = tx.QueryRowContext(ctx,
		`SELECT revision, role FROM memory_chat_messages WHERE scope = ? AND thread_id = ? AND message_id = ?`,
		msg.Scope, msg.ThreadID, msg.MessageID,
	).Scan(&curRev, &curRole)
	if errors.Is(err, sql.ErrNoRows) {
		return memory.ErrNotFound
	}
	if err != nil {
		return err
	}

	if msg.Role == "" {
		msg.Role = curRole
	}
	nextRev := curRev + 1
	now := time.Now().UTC()
	nowNanos := now.UnixNano()

	metaJSON, err := marshalMetadata(msg.Metadata)
	if err != nil {
		return err
	}

	recID := memory.ChatRecordID(msg.Scope, msg.ThreadID, msg.MessageID)
	if _, err := tx.ExecContext(ctx, `
		UPDATE memory_chat_messages
		SET role = ?, content = ?, metadata_json = ?, revision = ?, updated_at = ?
		WHERE scope = ? AND thread_id = ? AND message_id = ?
	`, msg.Role, msg.Content, metaJSON, nextRev, nowNanos, msg.Scope, msg.ThreadID, msg.MessageID); err != nil {
		return err
	}

	if err := idx.ReplaceTx(ctx, tx, memory.CollectionName(msg.Scope, memory.KindChat), recID, buildChatIndexRecords(msg, recID, nextRev, now)); err != nil {
		return err
	}

	return tx.Commit()
}

func (s *RecallStore) DeleteChat(ctx context.Context, scope, threadID, messageID string) error {
	if err := memory.ValidateScope(scope); err != nil {
		return err
	}
	if strings.TrimSpace(threadID) == "" {
		return fmt.Errorf("%w: thread_id is required", memory.ErrInvalidArgument)
	}
	if strings.TrimSpace(messageID) == "" {
		return fmt.Errorf("%w: message_id is required", memory.ErrInvalidArgument)
	}

	db, idx, err := s.ensureDB(ctx)
	if err != nil {
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var recID string
	var curRev int64
	err = tx.QueryRowContext(ctx,
		`SELECT id, revision FROM memory_chat_messages WHERE scope = ? AND thread_id = ? AND message_id = ?`,
		scope, threadID, messageID,
	).Scan(&recID, &curRev)
	if errors.Is(err, sql.ErrNoRows) {
		return memory.ErrNotFound
	}
	if err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM memory_chat_messages WHERE scope = ? AND thread_id = ? AND message_id = ?`,
		scope, threadID, messageID,
	); err != nil {
		return err
	}

	if err := deleteChatChunksTx(ctx, tx, idx, memory.CollectionName(scope, memory.KindChat), recID, curRev+1); err != nil {
		return err
	}

	return tx.Commit()
}

func (s *RecallStore) ForgetChat(ctx context.Context, scope, threadID string) error {
	if err := memory.ValidateScope(scope); err != nil {
		return err
	}
	if strings.TrimSpace(threadID) == "" {
		return fmt.Errorf("%w: thread_id is required for ForgetChat", memory.ErrInvalidArgument)
	}

	db, idx, err := s.ensureDB(ctx)
	if err != nil {
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	type chatRef struct {
		id  string
		rev int64
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT id, revision FROM memory_chat_messages WHERE scope = ? AND thread_id = ?`,
		scope, threadID,
	)
	if err != nil {
		return err
	}
	defer rows.Close()
	var refs []chatRef
	var maxRev int64
	for rows.Next() {
		var r chatRef
		if err := rows.Scan(&r.id, &r.rev); err != nil {
			return err
		}
		if r.rev > maxRev {
			maxRev = r.rev
		}
		refs = append(refs, r)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM memory_chat_messages WHERE scope = ? AND thread_id = ?`,
		scope, threadID,
	); err != nil {
		return err
	}

	for _, ref := range refs {
		if err := deleteChatChunksTx(ctx, tx, idx, memory.CollectionName(scope, memory.KindChat), ref.id, ref.rev+1); err != nil {
			return err
		}
	}

	// Durably fence the forgotten thread even if 0 indexed rows existed.
	var prevFence int64
	err = tx.QueryRowContext(ctx,
		`SELECT fence_revision FROM memory_chat_thread_fences WHERE scope = ? AND thread_id = ?`,
		scope, threadID,
	).Scan(&prevFence)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	nextFence := max(prevFence, maxRev) + 1
	nowNanos := time.Now().UTC().UnixNano()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO memory_chat_thread_fences (scope, thread_id, fence_revision, fenced_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(scope, thread_id) DO UPDATE SET
			fence_revision = excluded.fence_revision,
			fenced_at = excluded.fenced_at
	`, scope, threadID, nextFence, nowNanos); err != nil {
		return err
	}

	return tx.Commit()
}

func (s *RecallStore) Search(ctx context.Context, q memory.SearchQuery) ([]memory.SearchHit, error) {
	if err := q.Validate(); err != nil {
		return nil, err
	}

	_, idx, err := s.ensureDB(ctx)
	if err != nil {
		return nil, err
	}

	collection := memory.CollectionName(q.Scope, q.Kind)
	filters := map[string][]string{}
	switch q.Kind {
	case memory.KindFact:
		if q.Category != "" {
			filters["category"] = []string{q.Category}
		}
		if q.Tier != "" {
			filters["tier"] = []string{string(q.Tier)}
		}
	case memory.KindChat:
		if q.ThreadID != "" {
			filters["thread_id"] = []string{q.ThreadID}
		}
	}

	hybridQ := index.HybridQuery{
		Text:           q.Text,
		Collection:     collection,
		Filters:        filters,
		VectorQueries:  q.VectorQueries,
		Limit:          q.Limit,
		RRFK:           q.RRFK,
		CandidateLimit: q.CandidateLimit,
	}
	results, err := idx.SearchHybrid(ctx, hybridQ)
	if err != nil {
		if errors.Is(err, index.ErrDimensionMismatch) && len(q.VectorQueries) > 0 && strings.TrimSpace(q.Text) != "" {
			hybridQ.VectorQueries = nil
			results, err = idx.SearchHybrid(ctx, hybridQ)
		}
		if err != nil {
			return nil, err
		}
	}

	hits := make([]memory.SearchHit, 0, len(results))
	seenChat := make(map[string]struct{})
	for _, r := range results {
		id := r.Record.ID
		if q.Kind == memory.KindChat {
			if r.Record.ParentID != "" {
				id = r.Record.ParentID
			}
			if _, dup := seenChat[id]; dup {
				continue
			}
			seenChat[id] = struct{}{}
		}
		hit := memory.SearchHit{
			Kind:      q.Kind,
			ID:        id,
			Key:       r.Record.Metadata["key"],
			ThreadID:  r.Record.Metadata["thread_id"],
			MessageID: r.Record.Metadata["message_id"],
			Content:   r.Record.Content,
			Category:  r.Record.Metadata["category"],
			Tier:      memory.Tier(r.Record.Metadata["tier"]),
			Score:     r.Score,
			Ranks:     r.Ranks,
			Metadata:  r.Record.Metadata,
			Revision:  r.Record.Revision,
		}
		hits = append(hits, hit)
	}
	return hits, nil
}

func (s *RecallStore) ListPendingEmbeddingsFor(ctx context.Context, scope, modelSpace string, recordIDs []string) ([]memory.EmbeddingTarget, error) {
	if err := memory.ValidateScope(scope); err != nil {
		return nil, err
	}
	if strings.TrimSpace(modelSpace) == "" {
		return nil, fmt.Errorf("%w: model_space is required", memory.ErrInvalidArgument)
	}
	if len(recordIDs) == 0 {
		return nil, nil
	}

	// Deduplicate requested IDs without enumerating unrequested history.
	seen := make(map[string]struct{}, len(recordIDs))
	unique := make([]string, 0, len(recordIDs))
	for _, id := range recordIDs {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return nil, nil
	}

	db, _, err := s.ensureDB(ctx)
	if err != nil {
		return nil, err
	}

	placeholders := make([]string, len(unique))
	args := make([]any, 0, len(unique)*2+3)
	args = append(args, modelSpace, memory.CollectionName(scope, memory.KindFact), memory.CollectionName(scope, memory.KindChat))
	for i, id := range unique {
		placeholders[i] = "?"
		args = append(args, id)
	}
	for _, id := range unique {
		args = append(args, id)
	}

	inList := strings.Join(placeholders, ",")
	//nolint:gosec // placeholders are static "?" strings
	query := fmt.Sprintf(`
		SELECT r.id, r.collection, r.content, r.revision
		FROM rag_records r
		LEFT JOIN rag_vectors v
			ON v.record_id = r.id AND v.model_space = ?
		WHERE r.deleted = 0
			AND r.collection IN (?, ?)
			AND (r.id IN (%s) OR r.parent_id IN (%s))
			AND (v.record_id IS NULL OR v.revision < r.revision)
		ORDER BY r.parent_id ASC, r.chunk_index ASC
	`, inList, inList)

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var targets []memory.EmbeddingTarget
	for rows.Next() {
		var t memory.EmbeddingTarget
		if err := rows.Scan(&t.RecordID, &t.Collection, &t.Content, &t.Revision); err != nil {
			return nil, err
		}
		targets = append(targets, t)
	}
	return targets, rows.Err()
}

func (s *RecallStore) UpsertVectors(ctx context.Context, vectors []memory.VectorUpdate) error {
	if len(vectors) == 0 {
		return nil
	}

	db, idx, err := s.ensureDB(ctx)
	if err != nil {
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for _, v := range vectors {
		if err := idx.UpsertVectorTx(ctx, tx, index.Vector{
			RecordID:   v.RecordID,
			ModelSpace: v.ModelSpace,
			Values:     v.Values,
			Revision:   v.Revision,
		}); err != nil {
			if errors.Is(err, index.ErrStaleRevision) {
				return fmt.Errorf("%w: %w", memory.ErrConflict, err)
			}
			return err
		}
	}

	return tx.Commit()
}

const maxChatChunkRunes = 1000

// splitChatContent deterministically splits long chat content into rune-bounded chunks.
// Ordinary messages (<= maxRunes) produce a single chunk.
func splitChatContent(content string, maxRunes int) []string {
	runes := []rune(content)
	if len(runes) <= maxRunes || maxRunes <= 0 {
		return []string{content}
	}
	var chunks []string
	for start := 0; start < len(runes); {
		end := min(start+maxRunes, len(runes))
		if end < len(runes) {
			// Prefer splitting on a whitespace boundary in the back half of the window.
			minBreak := start + maxRunes/2
			for i := end; i > minBreak; i-- {
				if runes[i-1] == ' ' || runes[i-1] == '\n' || runes[i-1] == '\t' {
					end = i
					break
				}
			}
		}
		chunks = append(chunks, string(runes[start:end]))
		start = end
	}
	return chunks
}

func buildChatIndexRecords(msg memory.ChatMessage, parentID string, rev int64, now time.Time) []index.Record {
	parts := splitChatContent(msg.Content, maxChatChunkRunes)
	collection := memory.CollectionName(msg.Scope, memory.KindChat)
	recs := make([]index.Record, 0, len(parts))
	for i, part := range parts {
		meta := make(map[string]string, len(msg.Metadata)+4)
		maps.Copy(meta, msg.Metadata)
		meta["kind"] = memory.KindChat
		meta["thread_id"] = msg.ThreadID
		meta["message_id"] = msg.MessageID
		if msg.Role != "" {
			meta["role"] = msg.Role
		}
		recs = append(recs, index.Record{
			ID:         memory.ChatChunkRecordID(msg.Scope, msg.ThreadID, msg.MessageID, i),
			Collection: collection,
			ParentID:   parentID,
			ChunkIndex: i,
			Content:    part,
			Metadata:   meta,
			Revision:   rev,
			UpdatedAt:  now,
		})
	}
	return recs
}

func deleteChatChunksTx(ctx context.Context, tx *sql.Tx, idx *ragindexsqlite.Store, collection, parentID string, rev int64) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM rag_records WHERE deleted = 0 AND collection = ? AND parent_id = ?`,
		collection, parentID,
	)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := idx.DeleteAtTx(ctx, tx, id, rev); err != nil && !errors.Is(err, index.ErrNotFound) {
			return err
		}
	}
	return nil
}

func marshalMetadata(m map[string]string) (string, error) {
	if len(m) == 0 {
		return "{}", nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
