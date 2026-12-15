package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/subagent"
)

func TestMigration47To49_LegacySchemaUpgrade(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	defer db.Close()

	// Bootstrap and run migrations only up to 46.
	_, err = db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS sessions (id TEXT PRIMARY KEY, messages TEXT, created_at TEXT)`)
	require.NoError(t, err)
	mm := NewMigrationManager(db)
	all := getAllMigrations()
	require.NoError(t, mm.createMigrationsTable(ctx))
	for _, m := range all {
		if m.ID > 46 {
			break
		}
		require.NoError(t, mm.applyMigration(ctx, &m), "applying migration %d", m.ID)
	}

	// Seed a legacy session with recall_pins, turn_outcomes, turn_timings in execution_settings.
	legacySettings := executionSettings{
		AgentName:               "root-agent",
		MaxConsecutiveToolCalls: 12,
		RecallPins: []RecallPin{
			{SessionID: "root-1", AgentName: "root-agent", Namespace: "ns", PolicyID: "p1", EpochStart: -1, Content: strings.Repeat("x", 2048)},
			{SessionID: "root-1", AgentName: "root-agent", Namespace: "ns", PolicyID: "p1", EpochStart: 5, Content: strings.Repeat("y", 2048)},
		},
		TurnOutcomes:     map[string]string{"t1": "completed", "t2": "failed"},
		TurnOutcomeOrder: []string{"t1", "t2"},
		TurnTimings: map[string]TurnTiming{
			"t1": {Version: 1, Basis: TurnTimingBasisActiveWall, TurnID: "t1", DurationMs: 1200, Outcome: TurnTimingOutcomeCompleted},
			"t2": {Version: 1, Basis: TurnTimingBasisActiveWall, TurnID: "t2", DurationMs: 3400, Outcome: TurnTimingOutcomeFailed},
		},
	}
	legacyJSON, err := json.Marshal(legacySettings)
	require.NoError(t, err)

	now := time.Now().UTC().Format(time.RFC3339)
	_, err = db.ExecContext(ctx, `INSERT INTO sessions (id, origin, created_at, execution_settings) VALUES ('root-1', 'local', ?, ?)`, now, string(legacyJSON))
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO sessions (id, origin, parent_id, created_at) VALUES ('child-1', 'local', 'root-1', ?)`, now)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO session_items (session_id, position, item_type, message_json) VALUES ('root-1', 0, 'message', '{"role":"assistant","content":"hi","cost":0.25}')`)
	require.NoError(t, err)

	childRec := ChildRecord{
		RootSessionID:   "root-1",
		ParentSessionID: "root-1",
		Revision:        1,
		Node:            subagent.Node{ID: "node-alpha", SessionID: "child-1", Agent: "worker"},
	}
	childRecJSON, err := json.Marshal(childRec)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO child_records (session_id, root_session_id, parent_session_id, revision, record) VALUES ('child-1', 'root-1', 'root-1', 1, ?)`, string(childRecJSON))
	require.NoError(t, err)

	// Upgrade via NewSQLiteSessionStoreFromDB (runs migrations 47, 48, 49).
	store, err := NewSQLiteSessionStoreFromDB(ctx, db)
	require.NoError(t, err)

	// Verify child_records.node_id was backfilled.
	var nodeID string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT node_id FROM child_records WHERE session_id = 'child-1'`).Scan(&nodeID))
	require.Equal(t, "node-alpha", nodeID)

	// Verify session_items.message_role and message_cost were backfilled.
	var role string
	var cost float64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT message_role, message_cost FROM session_items WHERE session_id = 'root-1' AND position = 0`).Scan(&role, &cost))
	require.Equal(t, "assistant", role)
	require.InDelta(t, 0.25, cost, 1e-9)

	// Verify sessions.execution_settings was compacted.
	var compactSettings string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT execution_settings FROM sessions WHERE id = 'root-1'`).Scan(&compactSettings))
	require.NotContains(t, compactSettings, "recall_pins")
	require.NotContains(t, compactSettings, "turn_outcomes")
	require.NotContains(t, compactSettings, "turn_timings")
	require.Contains(t, compactSettings, "root-agent")

	// Verify GetSession and GetSessionMetadata return full fidelity.
	loaded, err := store.GetSession(ctx, "root-1")
	require.NoError(t, err)
	require.Equal(t, "root-agent", loaded.AgentName)
	require.Equal(t, 12, loaded.MaxConsecutiveToolCalls)
	require.Equal(t, legacySettings.RecallPins, loaded.RecallPins)
	require.Equal(t, legacySettings.TurnOutcomes, loaded.TurnOutcomes)
	require.Equal(t, legacySettings.TurnOutcomeOrder, loaded.TurnOutcomeOrder)
	require.Equal(t, legacySettings.TurnTimings, loaded.TurnTimings)

	meta, err := store.GetSessionMetadata(ctx, "root-1")
	require.NoError(t, err)
	require.Equal(t, legacySettings.RecallPins, meta.RecallPins)
	require.Equal(t, legacySettings.TurnOutcomes, meta.TurnOutcomes)
	require.Equal(t, legacySettings.TurnTimings, meta.TurnTimings)

	// Verify idempotency: re-running migrations is a no-op.
	require.NoError(t, NewMigrationManager(db).InitializeMigrations(ctx))
}

func explainPlan(t *testing.T, ctx context.Context, db *sql.DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	require.NoError(t, err)
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		lines = append(lines, detail)
	}
	require.NoError(t, rows.Err())
	return strings.Join(lines, "\n")
}

func TestPerformanceIndexes_ExplainQueryPlan(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, db := newTestSQLiteStore(t)
	defer store.Close()

	planPending := explainPlan(t, ctx, db,
		`SELECT id, position FROM session_items WHERE session_id = ? AND actor_pending = 1 AND actor_turn_id = ?`,
		"s1", "turn-1")
	require.Contains(t, planPending, "idx_session_items_pending_turn", "pending lookup plan: %s", planPending)

	planSummary := explainPlan(t, ctx, db,
		`SELECT id FROM session_items WHERE session_id = ? AND summary_text IS NOT NULL AND ? < first_kept_entry AND first_kept_entry < ?`,
		"s1", 1, 100)
	require.Contains(t, planSummary, "idx_session_items_summary_kept", "summary lookup plan: %s", planSummary)

	planChild := explainPlan(t, ctx, db,
		`SELECT 1 FROM child_records WHERE root_session_id = ? AND node_id = ? AND session_id != ?`,
		"root", "node-1", "child-1")
	require.Contains(t, planChild, "idx_child_records_root_node", "child_records plan: %s", planChild)
}

func TestCatalogMetricsTriggers_ScalarAndLegacyParity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, db := newTestSQLiteStore(t)
	defer store.Close()

	sess := New()
	require.NoError(t, store.AddSession(ctx, sess))

	// Go-written messages populate message_role and message_cost.
	id1, err := store.AddMessage(ctx, sess.ID, &Message{Message: chat.Message{Role: chat.MessageRoleUser, Content: "hello"}})
	require.NoError(t, err)
	_, err = store.AddMessage(ctx, sess.ID, &Message{Message: chat.Message{Role: chat.MessageRoleSystem, Content: "sys"}})
	require.NoError(t, err)
	id3, err := store.AddMessage(ctx, sess.ID, &Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "world", Cost: 0.42}})
	require.NoError(t, err)

	var numMsgs, itemMsgs int
	var catalogCost float64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT catalog_num_messages, catalog_item_messages, catalog_cost FROM sessions WHERE id = ?`, sess.ID).Scan(&numMsgs, &itemMsgs, &catalogCost))
	require.Equal(t, 2, numMsgs)
	require.Equal(t, 3, itemMsgs)
	require.InDelta(t, 0.42, catalogCost, 1e-9)

	// UpdateMessage updates scalar columns and catalog metrics.
	require.NoError(t, store.UpdateMessage(ctx, sess.ID, id3, &Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "updated", Cost: 1.50}}))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT catalog_num_messages, catalog_item_messages, catalog_cost FROM sessions WHERE id = ?`, sess.ID).Scan(&numMsgs, &itemMsgs, &catalogCost))
	require.Equal(t, 2, numMsgs)
	require.InDelta(t, 1.50, catalogCost, 1e-9)

	// Raw legacy SQL insert without message_role/message_cost still falls back to JSON extraction and validation.
	_, err = db.ExecContext(ctx, `INSERT INTO session_items (session_id, position, item_type, message_json) VALUES (?, 99, 'message', 'not-json')`, sess.ID)
	require.Error(t, err, "legacy raw insert with invalid JSON must still be rejected")

	_, err = db.ExecContext(ctx, `INSERT INTO session_items (session_id, position, item_type, message_json) VALUES (?, 100, 'message', '{"role":"assistant","content":"raw","cost":0.5}')`, sess.ID)
	require.NoError(t, err)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT catalog_num_messages, catalog_item_messages, catalog_cost FROM sessions WHERE id = ?`, sess.ID).Scan(&numMsgs, &itemMsgs, &catalogCost))
	require.Equal(t, 3, numMsgs)
	require.Equal(t, 4, itemMsgs)
	require.InDelta(t, 2.00, catalogCost, 1e-9)

	// Deleting a message decrements metrics cleanly.
	_, err = db.ExecContext(ctx, `DELETE FROM session_items WHERE id = ?`, id1)
	require.NoError(t, err)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT catalog_num_messages, catalog_item_messages, catalog_cost FROM sessions WHERE id = ?`, sess.ID).Scan(&numMsgs, &itemMsgs, &catalogCost))
	require.Equal(t, 2, numMsgs)
	require.Equal(t, 3, itemMsgs)
}

func TestConcurrentReadWritePools_Race(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "concurrent.db")

	writerDB, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_txlock=immediate")
	require.NoError(t, err)
	writerDB.SetMaxOpenConns(1)
	writerDB.SetMaxIdleConns(1)

	readerDB, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=query_only(ON)&_pragma=cache_size(-65536)&_pragma=temp_store(MEMORY)&_pragma=foreign_keys(1)")
	require.NoError(t, err)
	readerDB.SetMaxOpenConns(4)
	readerDB.SetMaxIdleConns(4)

	store, err := NewSQLiteSessionStoreFromDBWithReader(ctx, writerDB, readerDB)
	require.NoError(t, err)
	defer store.Close()

	// Verify WAL performance PRAGMAs on writer.
	var syncMode, cacheSize, tempStore int
	require.NoError(t, writerDB.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&syncMode))
	require.Equal(t, 2, syncMode, "expected synchronous=FULL (2) on writer in WAL mode")
	require.NoError(t, writerDB.QueryRowContext(ctx, `PRAGMA cache_size`).Scan(&cacheSize))
	require.Equal(t, -65536, cacheSize)
	require.NoError(t, writerDB.QueryRowContext(ctx, `PRAGMA temp_store`).Scan(&tempStore))
	require.Equal(t, 2, tempStore, "expected temp_store=MEMORY (2)")

	sess := New()
	require.NoError(t, store.AddSession(ctx, sess))

	// Read-your-own-writes across writer -> reader pool.
	got, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	require.Equal(t, sess.ID, got.ID)

	var wg sync.WaitGroup
	errCh := make(chan error, 8)

	// Writer goroutine
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 30 {
			if _, err := store.AddMessage(ctx, sess.ID, &Message{Message: chat.Message{Role: chat.MessageRoleUser, Content: fmt.Sprintf("msg-%d", i)}}); err != nil {
				errCh <- err
				return
			}
			sess.SetTurnOutcome(fmt.Sprintf("turn-%d", i), "completed")
			if err := store.UpdateSession(ctx, sess); err != nil {
				errCh <- err
				return
			}
		}
	}()

	// Concurrent reader goroutines
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 30 {
				if _, err := store.GetSessionMetadata(ctx, sess.ID); err != nil {
					errCh <- err
					return
				}
				if _, err := store.GetSessionSummaries(ctx); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}
}

func TestLargeSessionSyntheticScale(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping synthetic scale test in -short mode")
	}
	ctx := t.Context()
	store, db := newTestSQLiteStore(t)
	defer store.Close()

	root := New()
	root.AgentName = "orchestrator"
	for i := range 32 {
		root.RecallPins = append(root.RecallPins, RecallPin{
			SessionID: root.ID, AgentName: "orchestrator", Namespace: "ns", PolicyID: "p1",
			EpochStart: i, Content: strings.Repeat("p", 2048),
		})
	}
	for i := range 1000 {
		tid := fmt.Sprintf("turn-%04d", i)
		root.SetTurnOutcome(tid, "completed")
		root.SetTurnTiming(tid, TurnTiming{Version: 1, Basis: TurnTimingBasisActiveWall, TurnID: tid, DurationMs: int64(i + 100), Outcome: TurnTimingOutcomeCompleted})
	}
	require.NoError(t, store.AddSession(ctx, root))

	// Verify sessions.execution_settings stays tiny despite ~100KB of pins + 1000 turns.
	var settingsLen int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT length(execution_settings) FROM sessions WHERE id = ?`, root.ID).Scan(&settingsLen))
	require.Less(t, settingsLen, 1024, "execution_settings should be compact, got %d bytes", settingsLen)

	// Incremental UpdateSession adding 1 turn should be fast.
	root.SetTurnOutcome("turn-1000", "completed")
	start := time.Now()
	require.NoError(t, store.UpdateSession(ctx, root))
	require.Less(t, time.Since(start), 2*time.Second)

	// SettleSessionWithRecall must also keep sessions.execution_settings compact and update synced cache.
	root.SetTurnOutcome("turn-1001", "completed")
	require.NoError(t, store.SettleSessionWithRecall(ctx, root, nil))
	require.NoError(t, db.QueryRowContext(ctx, `SELECT length(execution_settings) FROM sessions WHERE id = ?`, root.ID).Scan(&settingsLen))
	require.Less(t, settingsLen, 1024, "execution_settings should remain compact after SettleSessionWithRecall, got %d bytes", settingsLen)
	reloaded, err := store.GetSessionMetadata(ctx, root.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", reloaded.TurnOutcomes["turn-1001"])

	// Bulk-seed 5,000 items + 1 pending user message and verify PromotePendingUserMessageWithID.
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO session_items (session_id, position, item_type, message_json, message_role, message_cost) VALUES (?, ?, 'message', '{"role":"user","content":"x"}', 'user', 0)`)
	require.NoError(t, err)
	for i := range 5000 {
		_, err = stmt.ExecContext(ctx, root.ID, i)
		require.NoError(t, err)
	}
	require.NoError(t, stmt.Close())
	_, err = tx.ExecContext(ctx, `INSERT INTO session_items (session_id, position, item_type, message_json, message_role, message_cost, actor_pending, actor_accepted, actor_turn_id) VALUES (?, 5000, 'message', '{"role":"user","content":"pending"}', 'user', 0, 1, 1, 'pending-5000')`, root.ID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	start = time.Now()
	_, err = store.PromotePendingUserMessageWithID(ctx, root.ID, "pending-5000")
	require.NoError(t, err)
	require.Less(t, time.Since(start), 2*time.Second)

	// Bulk-seed 1,365 child records and verify AdmitChild collision check uses node_id index.
	tx, err = db.BeginTx(ctx, nil)
	require.NoError(t, err)
	sessStmt, err := tx.PrepareContext(ctx, `INSERT INTO sessions (id, origin, parent_id, created_at) VALUES (?, 'local', ?, ?)`)
	require.NoError(t, err)
	recStmt, err := tx.PrepareContext(ctx, `INSERT INTO child_records (session_id, root_session_id, parent_session_id, revision, record, node_id) VALUES (?, ?, ?, 1, ?, ?)`)
	require.NoError(t, err)
	now := time.Now().UTC().Format(time.RFC3339)
	for i := range 1365 {
		cid := fmt.Sprintf("child-%04d", i)
		nid := fmt.Sprintf("node-%04d", i)
		recJSON := fmt.Sprintf(`{"RootSessionID":%q,"ParentSessionID":%q,"Revision":1,"Node":{"id":%q,"session_id":%q,"agent":"worker"}}`, root.ID, root.ID, nid, cid)
		_, err = sessStmt.ExecContext(ctx, cid, root.ID, now)
		require.NoError(t, err)
		_, err = recStmt.ExecContext(ctx, cid, root.ID, root.ID, recJSON, nid)
		require.NoError(t, err)
	}
	require.NoError(t, sessStmt.Close())
	require.NoError(t, recStmt.Close())
	require.NoError(t, tx.Commit())

	newChild := New()
	newChild.ParentID = root.ID
	start = time.Now()
	err = store.AdmitChild(ctx, ChildAdmission{
		Child: newChild,
		Record: ChildRecord{
			RootSessionID:   root.ID,
			ParentSessionID: root.ID,
			Revision:        1,
			Node:            subagent.Node{ID: "node-1365", SessionID: newChild.ID, Agent: "worker"},
		},
	})
	require.NoError(t, err)
	require.Less(t, time.Since(start), 2*time.Second)
}

func newTestSQLiteStore(t *testing.T) (*SQLiteSessionStore, *sql.DB) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_txlock=immediate")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	store, err := NewSQLiteSessionStoreFromDB(t.Context(), db)
	require.NoError(t, err)
	return store, db
}

func TestSQLiteSessionStore_WriterDurabilityFull(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "durability.db")

	writerDB, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=foreign_keys(1)&_txlock=immediate")
	require.NoError(t, err)
	writerDB.SetMaxOpenConns(1)
	writerDB.SetMaxIdleConns(1)

	store, err := NewSQLiteSessionStoreFromDB(ctx, writerDB)
	require.NoError(t, err)
	defer store.Close()

	syncMode, err := store.WriterSynchronousMode(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, syncMode, "writer must preserve PRAGMA synchronous=FULL (2)")
	require.NotEqual(t, 1, syncMode, "writer must not downgrade to PRAGMA synchronous=NORMAL (1)")
}
