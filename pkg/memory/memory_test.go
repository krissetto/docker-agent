package memory

import (
	"errors"
	"testing"
)

func TestTierValid(t *testing.T) {
	if !TierContext.Valid() {
		t.Fatal("expected TierContext to be valid")
	}
	if !TierLongTerm.Valid() {
		t.Fatal("expected TierLongTerm to be valid")
	}
	for _, bad := range []Tier{"", "core", "working", "archive", "CONTEXT"} {
		if bad.Valid() {
			t.Fatalf("expected tier %q to be invalid", bad)
		}
	}
}

func TestDeterministicIDsAndCollections(t *testing.T) {
	f1, f2 := FactRecordID("scope-a", "k1"), FactRecordID("scope-a", "k1")
	if f1 != f2 {
		t.Fatal("FactRecordID must be deterministic")
	}
	if FactRecordID("scope-a", "k1") == FactRecordID("scope-b", "k1") {
		t.Fatal("FactRecordID must differ across scopes")
	}
	// Delimiter collision check: ("a:b", "c") vs ("a", "b:c")
	if FactRecordID("a:b", "c") == FactRecordID("a", "b:c") {
		t.Fatal("FactRecordID must not collide across delimiter boundaries")
	}

	c1, c2 := ChatRecordID("s", "t1", "m1"), ChatRecordID("s", "t1", "m1")
	if c1 != c2 {
		t.Fatal("ChatRecordID must be deterministic")
	}
	if ChatRecordID("s", "t1", "m1") == ChatRecordID("s", "t1", "m2") {
		t.Fatal("ChatRecordID must differ across messages")
	}
	if ChatRecordID("s", "a:b", "c") == ChatRecordID("s", "a", "b:c") {
		t.Fatal("ChatRecordID must not collide across delimiter boundaries")
	}

	if CollectionName("s1", KindFact) == CollectionName("s1", KindChat) {
		t.Fatal("CollectionName must differ across kinds")
	}
	if CollectionName("s1", KindFact) == CollectionName("s2", KindFact) {
		t.Fatal("CollectionName must differ across scopes")
	}
}

func TestFactChangeValidate(t *testing.T) {
	neg := int64(-1)
	zero := int64(0)

	cases := []struct {
		name    string
		change  FactChange
		wantErr bool
	}{
		{
			name:   "valid upsert default op",
			change: FactChange{Key: "user.name", Text: "Ada", Tier: TierContext, ExpectedRevision: &zero},
		},
		{
			name:   "valid delete",
			change: FactChange{Op: FactOpDelete, Key: "user.name"},
		},
		{
			name:    "invalid op",
			change:  FactChange{Op: "replace", Key: "k", Text: "v", Tier: TierContext},
			wantErr: true,
		},
		{
			name:    "missing key",
			change:  FactChange{Text: "v", Tier: TierContext},
			wantErr: true,
		},
		{
			name:    "missing text on upsert",
			change:  FactChange{Key: "k", Tier: TierContext},
			wantErr: true,
		},
		{
			name:    "invalid tier on upsert",
			change:  FactChange{Key: "k", Text: "v", Tier: "archive"},
			wantErr: true,
		},
		{
			name:    "negative expected revision",
			change:  FactChange{Key: "k", Text: "v", Tier: TierLongTerm, ExpectedRevision: &neg},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.change.Validate()
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidArgument) {
					t.Fatalf("expected ErrInvalidArgument, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestSearchQueryValidate(t *testing.T) {
	if err := (SearchQuery{Scope: "s1", Kind: KindFact, Text: "hi"}).Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := (SearchQuery{Scope: "s1", Kind: KindChat, Text: "hi"}).Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := (SearchQuery{Scope: "s1", Kind: "", Text: "hi"}).Validate(); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for blank kind, got %v", err)
	}
	if err := (SearchQuery{Scope: "", Kind: KindFact}).Validate(); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for blank scope, got %v", err)
	}
	if err := (SearchQuery{Scope: "s1", Kind: KindFact, Tier: "bad"}).Validate(); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for bad tier, got %v", err)
	}
}

func TestChatMessageValidate(t *testing.T) {
	if err := (ChatMessage{Scope: "s", ThreadID: "t", MessageID: "m", Content: "hi"}).Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := (ChatMessage{Scope: "s", ThreadID: "", MessageID: "m"}).Validate(); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for blank thread_id, got %v", err)
	}
	if err := (ChatMessage{Scope: "s", ThreadID: "t", MessageID: ""}).Validate(); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for blank message_id, got %v", err)
	}
}
