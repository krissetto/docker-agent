package sqlite

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker/docker-agent/pkg/memory"
)

func newTestRecallStore(t *testing.T) (memory.Store, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "recall.db")
	store, err := NewRecallStore(dbPath)
	if err != nil {
		t.Fatalf("NewRecallStore: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return store, dbPath
}

func TestRecallStore_LazyOpen(t *testing.T) {
	store, dbPath := newTestRecallStore(t)

	if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected DB file not to exist before first op, got err=%v", err)
	}

	facts, err := store.Context(t.Context(), "scope-a", 10)
	if err != nil {
		t.Fatalf("Context: %v", err)
	}
	if len(facts) != 0 {
		t.Fatalf("expected 0 facts, got %d", len(facts))
	}
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("expected DB file to exist after first op, got err=%v", err)
	}
}

func TestRecallStore_ApplyFacts_TiersIdempotencyAndOCC(t *testing.T) {
	ctx := t.Context()
	store, _ := newTestRecallStore(t)
	scope := "workspace:alpha"

	zero := int64(0)
	err := store.ApplyFacts(ctx, scope, "req-1", []memory.FactChange{
		{Key: "lang", Text: "User prefers Go", Category: "prefs", Tier: memory.TierContext, ExpectedRevision: &zero},
		{Key: "city", Text: "Lives in Paris", Category: "bio", Tier: memory.TierLongTerm, ExpectedRevision: &zero},
	})
	if err != nil {
		t.Fatalf("ApplyFacts req-1: %v", err)
	}

	// Context returns only TierContext facts.
	ctxFacts, err := store.Context(ctx, scope, 10)
	if err != nil {
		t.Fatalf("Context: %v", err)
	}
	if len(ctxFacts) != 1 || ctxFacts[0].Key != "lang" || ctxFacts[0].Revision != 1 {
		t.Fatalf("unexpected context facts: %+v", ctxFacts)
	}

	// Replay same request_id is an idempotent no-op even though ExpectedRevision=0 would otherwise conflict.
	err = store.ApplyFacts(ctx, scope, "req-1", []memory.FactChange{
		{Key: "lang", Text: "User prefers Rust", Category: "prefs", Tier: memory.TierContext, ExpectedRevision: &zero},
	})
	if err != nil {
		t.Fatalf("idempotent replay failed: %v", err)
	}
	got, err := store.GetFact(ctx, scope, "lang")
	if err != nil {
		t.Fatalf("GetFact: %v", err)
	}
	if got.Text != "User prefers Go" || got.Revision != 1 {
		t.Fatalf("expected unchanged fact after replay, got %+v", got)
	}

	// Empty/no-op batch persists receipt so later reuse of same request_id is ignored.
	if err := store.ApplyFacts(ctx, scope, "req-empty", nil); err != nil {
		t.Fatalf("ApplyFacts empty: %v", err)
	}
	if err := store.ApplyFacts(ctx, scope, "req-empty", []memory.FactChange{
		{Key: "should-not-apply", Text: "nope", Tier: memory.TierContext},
	}); err != nil {
		t.Fatalf("ApplyFacts replay empty: %v", err)
	}
	if _, err := store.GetFact(ctx, scope, "should-not-apply"); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for replayed empty receipt, got %v", err)
	}

	// OCC conflict rolls back entire batch.
	stale := int64(0)
	err = store.ApplyFacts(ctx, scope, "req-conflict", []memory.FactChange{
		{Key: "new-key", Text: "should rollback", Tier: memory.TierContext},
		{Key: "lang", Text: "conflict update", Tier: memory.TierContext, ExpectedRevision: &stale},
	})
	if !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("expected ErrConflict, got %v", err)
	}
	if _, err := store.GetFact(ctx, scope, "new-key"); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("expected rolled-back key to not exist, got %v", err)
	}

	// Valid OCC update + delete in one batch.
	rev1 := int64(1)
	err = store.ApplyFacts(ctx, scope, "req-2", []memory.FactChange{
		{Key: "lang", Text: "User prefers Go 1.24", Category: "prefs", Tier: memory.TierContext, ExpectedRevision: &rev1},
		{Op: memory.FactOpDelete, Key: "city", ExpectedRevision: &rev1},
	})
	if err != nil {
		t.Fatalf("ApplyFacts req-2: %v", err)
	}
	got, err = store.GetFact(ctx, scope, "lang")
	if err != nil || got.Revision != 2 || got.Text != "User prefers Go 1.24" {
		t.Fatalf("unexpected updated fact: %+v, err=%v", got, err)
	}
	if _, err := store.GetFact(ctx, scope, "city"); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("expected deleted fact ErrNotFound, got %v", err)
	}
}

func TestRecallStore_ChatLifecycleAndForgetGuard(t *testing.T) {
	ctx := t.Context()
	store, _ := newTestRecallStore(t)
	scope := "workspace:chat"

	if err := store.UpsertChat(ctx, memory.ChatMessage{
		Scope:     scope,
		ThreadID:  "t1",
		MessageID: "m1",
		Role:      "user",
		Content:   "Deploying kubernetes cluster on staging",
	}); err != nil {
		t.Fatalf("UpsertChat m1: %v", err)
	}
	if err := store.UpsertChat(ctx, memory.ChatMessage{
		Scope:     scope,
		ThreadID:  "t2",
		MessageID: "m2",
		Role:      "user",
		Content:   "Deploying kubernetes cluster on production",
	}); err != nil {
		t.Fatalf("UpsertChat m2: %v", err)
	}

	// EditChat updates indexed content.
	if err := store.EditChat(ctx, memory.ChatMessage{
		Scope:     scope,
		ThreadID:  "t1",
		MessageID: "m1",
		Content:   "Migrating postgres database on staging",
	}); err != nil {
		t.Fatalf("EditChat: %v", err)
	}

	hits, err := store.Search(ctx, memory.SearchQuery{
		Scope: scope,
		Kind:  memory.KindChat,
		Text:  "postgres",
		Limit: 5,
	})
	if err != nil {
		t.Fatalf("Search chat: %v", err)
	}
	if len(hits) != 1 || hits[0].MessageID != "m1" || hits[0].Revision != 2 {
		t.Fatalf("unexpected chat search hits after edit: %+v", hits)
	}

	// Blank threadID must NEVER purge all chat.
	if err := store.ForgetChat(ctx, scope, ""); !errors.Is(err, memory.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for blank threadID, got %v", err)
	}

	// ForgetChat t1 only removes t1, leaving t2 intact.
	if err := store.ForgetChat(ctx, scope, "t1"); err != nil {
		t.Fatalf("ForgetChat t1: %v", err)
	}
	hits, err = store.Search(ctx, memory.SearchQuery{
		Scope: scope,
		Kind:  memory.KindChat,
		Text:  "postgres",
		Limit: 5,
	})
	if err != nil || len(hits) != 0 {
		t.Fatalf("expected 0 hits for forgotten thread t1, got %+v, err=%v", hits, err)
	}
	hits, err = store.Search(ctx, memory.SearchQuery{
		Scope: scope,
		Kind:  memory.KindChat,
		Text:  "production",
		Limit: 5,
	})
	if err != nil || len(hits) != 1 || hits[0].ThreadID != "t2" {
		t.Fatalf("expected t2 intact, got %+v, err=%v", hits, err)
	}

	// DeleteChat removes single message.
	if err := store.DeleteChat(ctx, scope, "t2", "m2"); err != nil {
		t.Fatalf("DeleteChat: %v", err)
	}
	hits, err = store.Search(ctx, memory.SearchQuery{
		Scope: scope,
		Kind:  memory.KindChat,
		Text:  "production",
		Limit: 5,
	})
	if err != nil || len(hits) != 0 {
		t.Fatalf("expected 0 hits after DeleteChat, got %+v, err=%v", hits, err)
	}
}

func TestRecallStore_TargetedVectorBackfillHybridSearchAndScopeIsolation(t *testing.T) {
	ctx := t.Context()
	store, _ := newTestRecallStore(t)

	if err := store.ApplyFacts(ctx, "scope-1", "r1", []memory.FactChange{
		{Key: "k1", Text: "alpha quantum computing", Tier: memory.TierLongTerm},
		{Key: "k2", Text: "beta gardening tips", Tier: memory.TierLongTerm},
	}); err != nil {
		t.Fatalf("ApplyFacts scope-1: %v", err)
	}
	if err := store.ApplyFacts(ctx, "scope-2", "r1", []memory.FactChange{
		{Key: "k1", Text: "alpha quantum computing in scope 2", Tier: memory.TierLongTerm},
	}); err != nil {
		t.Fatalf("ApplyFacts scope-2: %v", err)
	}

	id1 := memory.FactRecordID("scope-1", "k1")
	id2Scope2 := memory.FactRecordID("scope-2", "k1")

	// Targeted pending embeddings only returns requested IDs within scope-1 (never k2 or scope-2).
	pending, err := store.ListPendingEmbeddingsFor(ctx, "scope-1", "embed-v1", []string{id1, id2Scope2})
	if err != nil {
		t.Fatalf("ListPendingEmbeddingsFor: %v", err)
	}
	if len(pending) != 1 || pending[0].RecordID != id1 || pending[0].Revision != 1 {
		t.Fatalf("unexpected pending embeddings: %+v", pending)
	}

	// Backfill vector for id1.
	if err := store.UpsertVectors(ctx, []memory.VectorUpdate{
		{RecordID: id1, ModelSpace: "embed-v1", Values: []float64{1, 0, 0}, Revision: 1},
	}); err != nil {
		t.Fatalf("UpsertVectors: %v", err)
	}

	// No longer pending after backfill.
	pending, err = store.ListPendingEmbeddingsFor(ctx, "scope-1", "embed-v1", []string{id1})
	if err != nil {
		t.Fatalf("ListPendingEmbeddingsFor after backfill: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("expected 0 pending embeddings, got %+v", pending)
	}

	// Hybrid search respects scope isolation and explicit Kind.
	if _, err := store.Search(ctx, memory.SearchQuery{Scope: "scope-1", Text: "quantum"}); !errors.Is(err, memory.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument when Kind is blank, got %v", err)
	}
	hits, err := store.Search(ctx, memory.SearchQuery{
		Scope:         "scope-1",
		Kind:          memory.KindFact,
		Text:          "quantum",
		VectorQueries: map[string][]float64{"embed-v1": {1, 0, 0}},
		Limit:         5,
	})
	if err != nil {
		t.Fatalf("Search hybrid: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != id1 || hits[0].Key != "k1" {
		t.Fatalf("unexpected hybrid search hits: %+v", hits)
	}
}

func TestRecallStore_NestedNonExistingDir(t *testing.T) {
	nestedPath := filepath.Join(t.TempDir(), "nested", "sub", "dir", "recall.db")
	store, err := NewRecallStore(nestedPath)
	if err != nil {
		t.Fatalf("NewRecallStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	if _, err := os.Stat(filepath.Dir(nestedPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected nested dir not to exist before first op, got err=%v", err)
	}

	if err := store.ApplyFacts(t.Context(), "s1", "r1", []memory.FactChange{
		{Key: "k1", Text: "created nested dir", Tier: memory.TierContext},
	}); err != nil {
		t.Fatalf("ApplyFacts in nested dir: %v", err)
	}
	if _, err := os.Stat(nestedPath); err != nil {
		t.Fatalf("expected nested db file to exist, got %v", err)
	}
}

func TestRecallStore_UpsertChatRevisionFencingAndNoDuplicateReembed(t *testing.T) {
	ctx := t.Context()
	store, _ := newTestRecallStore(t)
	scope := "scope:chat-rev"
	recID := memory.ChatRecordID(scope, "t1", "m1")

	// Initial write at rev 2.
	if err := store.UpsertChat(ctx, memory.ChatMessage{
		Scope: scope, ThreadID: "t1", MessageID: "m1", Role: "user", Content: "hello v2", Revision: 2,
	}); err != nil {
		t.Fatalf("UpsertChat rev 2: %v", err)
	}

	// Embed rev 2.
	if err := store.UpsertVectors(ctx, []memory.VectorUpdate{
		{RecordID: recID, ModelSpace: "m1", Values: []float64{1, 0}, Revision: 2},
	}); err != nil {
		t.Fatalf("UpsertVectors rev 2: %v", err)
	}

	// Same rev + same payload -> idempotent no-op, does NOT bump rev or trigger re-embed.
	if err := store.UpsertChat(ctx, memory.ChatMessage{
		Scope: scope, ThreadID: "t1", MessageID: "m1", Role: "user", Content: "hello v2", Revision: 2,
	}); err != nil {
		t.Fatalf("UpsertChat identical rev 2: %v", err)
	}
	pending, err := store.ListPendingEmbeddingsFor(ctx, scope, "m1", []string{recID})
	if err != nil || len(pending) != 0 {
		t.Fatalf("expected 0 pending embeddings after identical upsert, got %+v, err=%v", pending, err)
	}

	// Same rev + different payload -> ErrConflict.
	if err := store.UpsertChat(ctx, memory.ChatMessage{
		Scope: scope, ThreadID: "t1", MessageID: "m1", Role: "user", Content: "mutated v2", Revision: 2,
	}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("expected ErrConflict for same rev different payload, got %v", err)
	}

	// Stale rev (< curRev) -> ErrConflict.
	if err := store.UpsertChat(ctx, memory.ChatMessage{
		Scope: scope, ThreadID: "t1", MessageID: "m1", Role: "user", Content: "stale v1", Revision: 1,
	}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("expected ErrConflict for stale rev 1, got %v", err)
	}

	// Newer rev (> curRev) -> updates and marks pending for re-embed.
	if err := store.UpsertChat(ctx, memory.ChatMessage{
		Scope: scope, ThreadID: "t1", MessageID: "m1", Role: "user", Content: "hello v3", Revision: 3,
	}); err != nil {
		t.Fatalf("UpsertChat rev 3: %v", err)
	}
	pending, err = store.ListPendingEmbeddingsFor(ctx, scope, "m1", []string{recID})
	if err != nil || len(pending) != 1 || pending[0].Revision != 3 {
		t.Fatalf("expected pending embedding at rev 3, got %+v, err=%v", pending, err)
	}
}

func TestRecallStore_ForgetChatDurableFenceZeroRows(t *testing.T) {
	ctx := t.Context()
	store, _ := newTestRecallStore(t)
	scope := "scope:fence"

	// Forget a thread that has 0 indexed rows.
	if err := store.ForgetChat(ctx, scope, "ghost-thread"); err != nil {
		t.Fatalf("ForgetChat ghost-thread: %v", err)
	}

	// Subsequent stale worker writes to that thread must be rejected.
	if err := store.UpsertChat(ctx, memory.ChatMessage{
		Scope: scope, ThreadID: "ghost-thread", MessageID: "m1", Role: "user", Content: "late write",
	}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("expected ErrConflict on write to forgotten thread, got %v", err)
	}
	if err := store.EditChat(ctx, memory.ChatMessage{
		Scope: scope, ThreadID: "ghost-thread", MessageID: "m1", Content: "late edit",
	}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("expected ErrConflict on edit to forgotten thread, got %v", err)
	}
}

func TestRecallStore_UpsertVectorsRollbackOnStale(t *testing.T) {
	ctx := t.Context()
	store, _ := newTestRecallStore(t)
	scope := "scope:vec-rb"

	if err := store.ApplyFacts(ctx, scope, "r1", []memory.FactChange{
		{Key: "f1", Text: "first fact", Tier: memory.TierLongTerm},
		{Key: "f2", Text: "second fact", Tier: memory.TierLongTerm},
	}); err != nil {
		t.Fatalf("ApplyFacts r1: %v", err)
	}
	// Bump f2 to rev 2.
	if err := store.ApplyFacts(ctx, scope, "r2", []memory.FactChange{
		{Key: "f2", Text: "second fact v2", Tier: memory.TierLongTerm},
	}); err != nil {
		t.Fatalf("ApplyFacts r2: %v", err)
	}

	id1 := memory.FactRecordID(scope, "f1")
	id2 := memory.FactRecordID(scope, "f2")

	// Batch has valid vector for f1 (rev 1) and stale vector for f2 (rev 1 < current rev 2).
	err := store.UpsertVectors(ctx, []memory.VectorUpdate{
		{RecordID: id1, ModelSpace: "m1", Values: []float64{1, 0}, Revision: 1},
		{RecordID: id2, ModelSpace: "m1", Values: []float64{0, 1}, Revision: 1},
	})
	if !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("expected ErrConflict on stale vector, got %v", err)
	}

	// Verify f1 was rolled back (still pending).
	pending, err := store.ListPendingEmbeddingsFor(ctx, scope, "m1", []string{id1, id2})
	if err != nil {
		t.Fatalf("ListPendingEmbeddingsFor: %v", err)
	}
	if len(pending) != 2 {
		t.Fatalf("expected both f1 and f2 pending after rollback, got %+v", pending)
	}
}

func TestRecallStore_LongChatChunkingEditShorteningAndDedup(t *testing.T) {
	ctx := t.Context()
	store, _ := newTestRecallStore(t)
	scope := "scope:chunking"

	// Build a long message spanning 3 chunks with distinct searchable tokens.
	chunkA := "zephyr "
	pad := strings.Repeat("ordinary filler words ", 120)
	longContent := chunkA + pad + " midtoken " + pad + " tailtoken"

	if err := store.UpsertChat(ctx, memory.ChatMessage{
		Scope: scope, ThreadID: "t1", MessageID: "m1", Role: "user", Content: longContent,
	}); err != nil {
		t.Fatalf("UpsertChat long: %v", err)
	}

	parentID := memory.ChatRecordID(scope, "t1", "m1")

	// Targeted embedding expansion for parentID returns all chunks for m1.
	pending, err := store.ListPendingEmbeddingsFor(ctx, scope, "embed-v1", []string{parentID})
	if err != nil {
		t.Fatalf("ListPendingEmbeddingsFor: %v", err)
	}
	if len(pending) < 2 {
		t.Fatalf("expected multiple chunks for long message, got %d", len(pending))
	}

	// Search matching multiple chunks ("ordinary") deduplicates to 1 hit per message with parentID.
	hits, err := store.Search(ctx, memory.SearchQuery{
		Scope: scope, Kind: memory.KindChat, Text: "ordinary", Limit: 10,
	})
	if err != nil {
		t.Fatalf("Search ordinary: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != parentID || hits[0].MessageID != "m1" {
		t.Fatalf("expected 1 deduplicated hit with parentID %q, got %+v", parentID, hits)
	}

	// Tail token is searchable before shortening.
	hits, err = store.Search(ctx, memory.SearchQuery{
		Scope: scope, Kind: memory.KindChat, Text: "tailtoken", Limit: 5,
	})
	if err != nil || len(hits) != 1 {
		t.Fatalf("expected 1 hit for tailtoken before edit, got %+v, err=%v", hits, err)
	}

	// Edit shortening replaces with 1 chunk and removes stale tail chunks.
	if err := store.EditChat(ctx, memory.ChatMessage{
		Scope: scope, ThreadID: "t1", MessageID: "m1", Content: "shortened message only",
	}); err != nil {
		t.Fatalf("EditChat shorten: %v", err)
	}

	hits, err = store.Search(ctx, memory.SearchQuery{
		Scope: scope, Kind: memory.KindChat, Text: "tailtoken", Limit: 5,
	})
	if err != nil || len(hits) != 0 {
		t.Fatalf("expected 0 hits for stale tailtoken after shortening, got %+v, err=%v", hits, err)
	}

	pending, err = store.ListPendingEmbeddingsFor(ctx, scope, "embed-v1", []string{parentID})
	if err != nil {
		t.Fatalf("ListPendingEmbeddingsFor after shorten: %v", err)
	}
	if len(pending) != 1 || pending[0].RecordID != parentID || pending[0].Revision != 2 {
		t.Fatalf("expected 1 pending chunk at rev 2 after shorten, got %+v", pending)
	}

	// Fact provenance preserves SourceRequestID.
	if err := store.ApplyFacts(ctx, scope, "job-req-42", []memory.FactChange{
		{Key: "prov", Text: "tracked provenance", Tier: memory.TierContext},
	}); err != nil {
		t.Fatalf("ApplyFacts provenance: %v", err)
	}
	f, err := store.GetFact(ctx, scope, "prov")
	if err != nil || f.SourceRequestID != "job-req-42" {
		t.Fatalf("expected SourceRequestID=job-req-42, got %+v, err=%v", f, err)
	}
}

func TestRecallStore_EditChatExplicitRevisionOutOfOrderAndTombstone(t *testing.T) {
	ctx := t.Context()
	store, _ := newTestRecallStore(t)
	scope := "scope:edit-ooo"

	// Public edit (rev 2) arrives BEFORE the initial projection job (rev 1).
	if err := store.EditChat(ctx, memory.ChatMessage{
		Scope: scope, ThreadID: "t1", MessageID: "m1", Role: "user", Content: "edited public text", Revision: 2,
	}); err != nil {
		t.Fatalf("EditChat rev 2 before initial upsert: %v", err)
	}

	// Stale initial job (rev 1) must be fenced as ErrConflict.
	if err := store.UpsertChat(ctx, memory.ChatMessage{
		Scope: scope, ThreadID: "t1", MessageID: "m1", Role: "user", Content: "initial text", Revision: 1,
	}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("expected ErrConflict for stale rev 1 replay, got %v", err)
	}

	// Identical rev 2 replay is an idempotent no-op.
	if err := store.EditChat(ctx, memory.ChatMessage{
		Scope: scope, ThreadID: "t1", MessageID: "m1", Role: "user", Content: "edited public text", Revision: 2,
	}); err != nil {
		t.Fatalf("idempotent EditChat rev 2 replay: %v", err)
	}

	// Private transition deletes the message (tombstones rev 3 in index).
	if err := store.DeleteChat(ctx, scope, "t1", "m1"); err != nil {
		t.Fatalf("DeleteChat: %v", err)
	}

	// Stale edit at rev 3 (<= tombstone rev 3) is fenced by index tombstone.
	if err := store.EditChat(ctx, memory.ChatMessage{
		Scope: scope, ThreadID: "t1", MessageID: "m1", Role: "user", Content: "stale restore", Revision: 3,
	}); !errors.Is(err, memory.ErrConflict) {
		t.Fatalf("expected ErrConflict for edit at tombstone rev 3, got %v", err)
	}

	// Private -> public visibility transition at rev 4 restores the message and makes it searchable.
	if err := store.EditChat(ctx, memory.ChatMessage{
		Scope: scope, ThreadID: "t1", MessageID: "m1", Role: "user", Content: "restored public visibility", Revision: 4,
	}); err != nil {
		t.Fatalf("EditChat rev 4 restore: %v", err)
	}

	hits, err := store.Search(ctx, memory.SearchQuery{
		Scope: scope, Kind: memory.KindChat, Text: "restored visibility", Limit: 5,
	})
	if err != nil || len(hits) != 1 || hits[0].Revision != 4 {
		t.Fatalf("expected restored message at rev 4, got %+v, err=%v", hits, err)
	}
}

func TestRecallStore_SearchDegradesToFTSOnDimensionMismatch(t *testing.T) {
	ctx := t.Context()
	store, _ := newTestRecallStore(t)
	scope := "scope:dim-degrade"

	if err := store.ApplyFacts(ctx, scope, "r1", []memory.FactChange{
		{Key: "k1", Text: "nebula astrophysics notes", Tier: memory.TierLongTerm},
	}); err != nil {
		t.Fatalf("ApplyFacts: %v", err)
	}
	id1 := memory.FactRecordID(scope, "k1")

	// Establish 3D model space.
	if err := store.UpsertVectors(ctx, []memory.VectorUpdate{
		{RecordID: id1, ModelSpace: "embed-3d", Values: []float64{1, 0, 0}, Revision: 1},
	}); err != nil {
		t.Fatalf("UpsertVectors: %v", err)
	}

	// Query with mismatched 2D vector degrades gracefully to FTS and returns lexical hit.
	hits, err := store.Search(ctx, memory.SearchQuery{
		Scope:         scope,
		Kind:          memory.KindFact,
		Text:          "nebula",
		VectorQueries: map[string][]float64{"embed-3d": {1, 0}},
		Limit:         5,
	})
	if err != nil {
		t.Fatalf("expected FTS fallback on dimension mismatch, got err=%v", err)
	}
	if len(hits) != 1 || hits[0].ID != id1 {
		t.Fatalf("expected 1 FTS fallback hit, got %+v", hits)
	}
}
