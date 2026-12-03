package session

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/subagent"
)

func TestRecallProjectMessage(t *testing.T) {
	t.Parallel()

	t.Run("real user message projects", func(t *testing.T) {
		msg := &Message{
			InputOrigin: InputOriginUser,
			Message:     chat.Message{Role: chat.MessageRoleUser, Content: "hello recall"},
		}
		role, text := RecallProjectMessage(msg)
		assert.Equal(t, "user", role)
		assert.Equal(t, "hello recall", text)
		assert.NotEmpty(t, RecallMessageContentHash(msg))
	})

	t.Run("excludes legacy agent runtime pending implicit displayOnly and non-chat roles", func(t *testing.T) {
		cases := []struct {
			name string
			msg  *Message
		}{
			{"nil", nil},
			{"legacy user origin empty", &Message{Message: chat.Message{Role: chat.MessageRoleUser, Content: "hi"}}},
			{"agent origin", &Message{InputOrigin: InputOriginAgent, Message: chat.Message{Role: chat.MessageRoleUser, Content: "hi"}}},
			{"runtime origin", &Message{InputOrigin: InputOriginRuntime, Message: chat.Message{Role: chat.MessageRoleUser, Content: "hi"}}},
			{"pending user", &Message{InputOrigin: InputOriginUser, Pending: true, Message: chat.Message{Role: chat.MessageRoleUser, Content: "hi"}}},
			{"implicit user", &Message{InputOrigin: InputOriginUser, Implicit: true, Message: chat.Message{Role: chat.MessageRoleUser, Content: "hi"}}},
			{"displayOnly assistant", &Message{DisplayOnly: true, Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "hi"}}},
			{"system role", &Message{Message: chat.Message{Role: chat.MessageRoleSystem, Content: "sys"}}},
			{"tool role", &Message{Message: chat.Message{Role: chat.MessageRoleTool, Content: "tool output"}}},
			{"whitespace only", &Message{InputOrigin: InputOriginUser, Message: chat.Message{Role: chat.MessageRoleUser, Content: "   \n\t "}}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				role, text := RecallProjectMessage(tc.msg)
				assert.Empty(t, role)
				assert.Empty(t, text)
				assert.Empty(t, RecallMessageContentHash(tc.msg))
			})
		}
	})

	t.Run("assistant presentation projects only AssistantPartContent and omits reasoning/tool", func(t *testing.T) {
		msg := &Message{
			AgentName: "root",
			Message: chat.Message{
				Role:             chat.MessageRoleAssistant,
				Content:          "fallback content",
				ReasoningContent: "secret chain of thought",
				Presentation: []chat.AssistantPart{
					{Type: chat.AssistantPartReasoning, Text: "hidden reasoning"},
					{Type: chat.AssistantPartContent, Text: "visible answer"},
				},
			},
		}
		role, text := RecallProjectMessage(msg)
		assert.Equal(t, "assistant", role)
		assert.Equal(t, "visible answer", text)
		assert.NotContains(t, text, "hidden reasoning")
		assert.NotContains(t, text, "secret chain of thought")
	})

	t.Run("assistant presentation with only reasoning is excluded", func(t *testing.T) {
		msg := &Message{
			AgentName: "root",
			Message: chat.Message{
				Role:    chat.MessageRoleAssistant,
				Content: "fallback should not leak",
				Presentation: []chat.AssistantPart{
					{Type: chat.AssistantPartReasoning, Text: "only reasoning"},
				},
			},
		}
		role, text := RecallProjectMessage(msg)
		assert.Empty(t, role)
		assert.Empty(t, text)
		assert.Empty(t, RecallMessageContentHash(msg))
	})

	t.Run("user multi-content projects only text parts and omits attachments", func(t *testing.T) {
		msg := &Message{
			InputOrigin: InputOriginUser,
			Message: chat.Message{
				Role: chat.MessageRoleUser,
				MultiContent: []chat.MessagePart{
					{Type: chat.MessagePartTypeText, Text: "line one"},
					{Type: chat.MessagePartTypeImageURL, Text: "ignored"},
					{Type: chat.MessagePartTypeText, Text: "line two"},
				},
			},
		}
		role, text := RecallProjectMessage(msg)
		assert.Equal(t, "user", role)
		assert.Equal(t, "line one\nline two", text)
	})
}

func TestRecallOutboxStore_BothBackends(t *testing.T) {
	t.Parallel()

	backends := []struct {
		name    string
		newFunc func(t *testing.T) (Store, RecallOutboxStore)
	}{
		{
			name: "in-memory",
			newFunc: func(t *testing.T) (Store, RecallOutboxStore) {
				t.Helper()
				st := NewInMemorySessionStore()
				return st, st.(RecallOutboxStore)
			},
		},
		{
			name: "sqlite",
			newFunc: func(t *testing.T) (Store, RecallOutboxStore) {
				t.Helper()
				st, err := newSQLiteStoreForTest(t, filepath.Join(t.TempDir(), "recall.db"))
				require.NoError(t, err)
				t.Cleanup(func() { _ = st.Close() })
				return st, st.(RecallOutboxStore)
			},
		},
	}

	for _, b := range backends {
		t.Run(b.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()

			t.Run("only direct parent tasks project in admitted child sessions", func(t *testing.T) {
				st, outbox := b.newFunc(t)
				root := New()
				require.NoError(t, st.AddSession(ctx, root))
				child := coordinationAdmission(root.ID)
				child.Record.Node.Parent = subagent.SessionRootID(root.ID)
				require.NoError(t, st.(CoordinationStore).AdmitChild(ctx, child))
				unadmitted := New(WithAsyncSubagent(true), WithParentID(root.ID))
				require.NoError(t, st.AddSession(ctx, unadmitted))
				task := UserMessage("task payload")
				task.InputOrigin, task.SenderID = InputOriginAgent, root.ID
				projected := child.Record.RecallMessageContentHash(task)
				require.NotEmpty(t, projected)
				human := *task
				human.InputOrigin = InputOriginUser
				require.NotEqual(t, projected, RecallMessageContentHash(&human))

				for _, sess := range []*Session{root, unadmitted, child.Child} {
					id, err := st.AddMessage(ctx, sess.ID, task)
					require.NoError(t, err)
					ref := RecallSourceRef{SessionID: sess.ID, MessageID: id, ContentHash: projected, Revision: 1}
					job := RecallJob{RecallWorkDescriptor: RecallWorkDescriptor{JobID: "parent-task", ScopeKey: "test", Kind: RecallJobKindIndex, SessionID: sess.ID, SourceRefs: []RecallSourceRef{ref}}}
					valid, err := outbox.ValidateRecallSource(ctx, ref)
					require.NoError(t, err)
					validation, err := outbox.RevalidateRecallJob(ctx, job)
					require.NoError(t, err)
					messages, err := outbox.ReadRecallSources(ctx, job)
					if sess.ID != child.Child.ID {
						assert.False(t, valid)
						assert.False(t, validation.Valid)
						require.ErrorIs(t, err, ErrRecallSourceStale)
						continue
					}
					require.NoError(t, err)
					require.True(t, valid)
					require.True(t, validation.Valid)
					require.Len(t, messages, 1)
					assert.Equal(t, "agent", messages[0].Role)
					require.NoError(t, outbox.EnqueueRecallJobs(ctx, []RecallWorkDescriptor{job.RecallWorkDescriptor}))
					edited := *task
					edited.SenderID = string(child.Record.Node.Parent) // authorized parent via tree routing
					require.NoError(t, st.UpdateMessage(ctx, sess.ID, id, &edited))
					valid, err = outbox.ValidateRecallSource(ctx, ref)
					require.NoError(t, err)
					assert.False(t, valid, "original sender binding is stale")
					jobs, err := outbox.ListRecallJobs(ctx, "test", sess.ID, RecallJobStatusPending)
					require.NoError(t, err)
					require.Len(t, jobs, 1)
					assert.Equal(t, RecallJobKindEdit, jobs[0].Kind)
					_, err = outbox.ReadRecallSources(ctx, jobs[0])
					require.NoError(t, err)
					edited.SenderID = "sibling-or-child"
					require.NoError(t, st.UpdateMessage(ctx, sess.ID, id, &edited))
					_, err = outbox.ReadRecallSources(ctx, jobs[0])
					require.ErrorIs(t, err, ErrRecallSourceStale)
					jobs, err = outbox.ListRecallJobs(ctx, "test", sess.ID, RecallJobStatusPending)
					require.NoError(t, err)
					require.Len(t, jobs, 1)
					assert.Equal(t, RecallJobKindRemove, jobs[0].Kind)
				}
				for _, f := range []func(*Message){
					func(m *Message) { m.Pending = true }, func(m *Message) { m.DisplayOnly = true }, func(m *Message) { m.Implicit = true },
					func(m *Message) { m.InputOrigin = InputOriginRuntime }, func(m *Message) { m.ReportOutcome = ReportOutcomeFinished },
					func(m *Message) { m.Message.Role = chat.MessageRoleAssistant }, func(m *Message) { m.SenderID = "" },
				} {
					m := *task
					f(&m)
					assert.Empty(t, child.Record.RecallMessageContentHash(&m))
				}
			})

			t.Run("settle claim renew retry ack and scope isolation", func(t *testing.T) {
				st, outbox := b.newFunc(t)
				sess := New(WithTitle("Recall Test"))
				require.NoError(t, st.AddSession(ctx, sess))

				userMsg := &Message{
					InputOrigin: InputOriginUser,
					Message:     chat.Message{Role: chat.MessageRoleUser, Content: "remember this fact"},
				}
				msgID, err := st.AddMessage(ctx, sess.ID, userMsg)
				require.NoError(t, err)
				hash := RecallMessageContentHash(userMsg)

				sess.Title = "Settled Title"
				descA := RecallWorkDescriptor{
					JobID:        "job-a-1",
					ScopeKey:     "scope-A",
					SessionID:    sess.ID,
					Kind:         RecallJobKindIndex,
					TurnID:       "turn-1",
					MetadataJSON: `{"team":"alpha"}`,
					SourceRefs: []RecallSourceRef{{
						SessionID:   sess.ID,
						MessageID:   msgID,
						ContentHash: hash,
						Revision:    1,
					}},
				}
				descB := RecallWorkDescriptor{
					JobID:     "job-b-1",
					ScopeKey:  "scope-B",
					SessionID: sess.ID,
					Kind:      RecallJobKindIndex,
					SourceRefs: []RecallSourceRef{{
						SessionID:   sess.ID,
						MessageID:   msgID,
						ContentHash: hash,
						Revision:    1,
					}},
				}

				require.NoError(t, outbox.SettleSessionWithRecall(ctx, sess, []RecallWorkDescriptor{descA, descB}))
				// Duplicate job ID is idempotent.
				require.NoError(t, outbox.SettleSessionWithRecall(ctx, sess, []RecallWorkDescriptor{descA}))

				loaded, err := st.GetSession(ctx, sess.ID)
				require.NoError(t, err)
				assert.Equal(t, "Settled Title", loaded.Title)

				// Empty scope is rejected.
				_, err = outbox.ClaimRecallJobs(ctx, RecallClaimOptions{WorkerID: "w1"})
				require.ErrorIs(t, err, ErrRecallEmptyScope)

				t0 := time.Now().UTC().Add(time.Minute)
				// Worker for scope-A claims only scope-A job.
				claimed, err := outbox.ClaimRecallJobs(ctx, RecallClaimOptions{
					ScopeKey:      "scope-A",
					WorkerID:      "worker-a",
					LeaseDuration: 10 * time.Second,
					Limit:         10,
					Now:           t0,
				})
				require.NoError(t, err)
				require.Len(t, claimed, 1)
				assert.Equal(t, "job-a-1", claimed[0].JobID)
				assert.Equal(t, RecallJobStatusLeased, claimed[0].Status)
				assert.Equal(t, 1, claimed[0].Attempts)
				assert.NotEmpty(t, claimed[0].LeaseToken)

				// Detached read & validation succeed.
				msgs, err := outbox.ReadRecallSources(ctx, claimed[0])
				require.NoError(t, err)
				require.Len(t, msgs, 1)
				assert.Equal(t, RecallMessage{MessageID: msgID, Role: "user", Text: "remember this fact"}, msgs[0])

				ok, err := outbox.ValidateRecallSource(ctx, claimed[0].SourceRefs[0])
				require.NoError(t, err)
				assert.True(t, ok)

				// ValidateRecallSource fails closed when ContentHash is empty.
				ok, err = outbox.ValidateRecallSource(ctx, RecallSourceRef{SessionID: sess.ID, MessageID: msgID, ContentHash: ""})
				require.NoError(t, err)
				assert.False(t, ok)

				// EnqueueRecallJobs rejects empty ContentHash and foreign session refs.
				require.ErrorIs(t, outbox.EnqueueRecallJobs(ctx, []RecallWorkDescriptor{{
					JobID: "bad-empty-hash", ScopeKey: "scope-A", SessionID: sess.ID, Kind: RecallJobKindIndex,
					SourceRefs: []RecallSourceRef{{SessionID: sess.ID, MessageID: msgID}},
				}}), ErrRecallInvalidDescriptor)
				require.ErrorIs(t, outbox.EnqueueRecallJobs(ctx, []RecallWorkDescriptor{{
					JobID: "bad-foreign-sess", ScopeKey: "scope-A", SessionID: sess.ID, Kind: RecallJobKindIndex,
					SourceRefs: []RecallSourceRef{{SessionID: "other-session", MessageID: msgID, ContentHash: hash}},
				}}), ErrRecallInvalidDescriptor)

				// ReadRecallSources rejects foreign session ref and empty ContentHash.
				_, err = outbox.ReadRecallSources(ctx, RecallJob{RecallWorkDescriptor: RecallWorkDescriptor{
					SessionID: sess.ID, SourceRefs: []RecallSourceRef{{SessionID: "other-session", MessageID: msgID, ContentHash: hash}},
				}})
				require.ErrorIs(t, err, ErrRecallSourceStale)
				_, err = outbox.ReadRecallSources(ctx, RecallJob{RecallWorkDescriptor: RecallWorkDescriptor{
					SessionID: sess.ID, SourceRefs: []RecallSourceRef{{SessionID: sess.ID, MessageID: msgID, ContentHash: ""}},
				}})
				require.ErrorIs(t, err, ErrRecallSourceStale)

				// Renew with wrong token fails; right token succeeds.
				require.ErrorIs(t, outbox.RenewRecallLease(ctx, claimed[0].JobID, "wrong", 10*time.Second, t0.Add(5*time.Second)), ErrRecallLeaseMismatch)
				require.NoError(t, outbox.RenewRecallLease(ctx, claimed[0].JobID, claimed[0].LeaseToken, 20*time.Second, t0.Add(5*time.Second)))

				// Crash recovery: after lease expires, another worker reclaims it.
				reclaimed, err := outbox.ClaimRecallJobs(ctx, RecallClaimOptions{
					ScopeKey:      "scope-A",
					WorkerID:      "worker-a-2",
					LeaseDuration: 10 * time.Second,
					Limit:         10,
					Now:           t0.Add(30 * time.Second),
				})
				require.NoError(t, err)
				require.Len(t, reclaimed, 1)
				assert.Equal(t, 2, reclaimed[0].Attempts)
				assert.NotEqual(t, claimed[0].LeaseToken, reclaimed[0].LeaseToken)

				// Old worker cannot ack with stale lease token.
				require.ErrorIs(t, outbox.AckRecallJob(ctx, claimed[0].JobID, claimed[0].LeaseToken, t0.Add(31*time.Second)), ErrRecallLeaseMismatch)

				// Retry with backoff makes job unavailable until backoff elapses.
				require.NoError(t, outbox.RetryRecallJob(ctx, reclaimed[0].JobID, reclaimed[0].LeaseToken, RecallRetryOptions{
					Backoff:     15 * time.Second,
					LastError:   "transient error",
					MaxAttempts: 3,
					Now:         t0.Add(31 * time.Second),
				}))
				noneYet, err := outbox.ClaimRecallJobs(ctx, RecallClaimOptions{
					ScopeKey: "scope-A",
					WorkerID: "worker-a-3",
					Now:      t0.Add(40 * time.Second),
				})
				require.NoError(t, err)
				assert.Empty(t, noneYet)

				// Claimable after backoff, then ack completes it.
				third, err := outbox.ClaimRecallJobs(ctx, RecallClaimOptions{
					ScopeKey: "scope-A",
					WorkerID: "worker-a-3",
					Now:      t0.Add(50 * time.Second),
				})
				require.NoError(t, err)
				require.Len(t, third, 1)
				assert.Equal(t, 3, third[0].Attempts)
				require.NoError(t, outbox.AckRecallJob(ctx, third[0].JobID, third[0].LeaseToken, t0.Add(51*time.Second)))

				// Scope-B job is still untouched and pending.
				bJobs, err := outbox.ListRecallJobs(ctx, "scope-B", sess.ID, RecallJobStatusPending)
				require.NoError(t, err)
				require.Len(t, bJobs, 1)
				assert.Equal(t, "job-b-1", bJobs[0].JobID)
			})

			t.Run("edit invalidation preserves independent jobs and derives edit job; private edit cannot validate", func(t *testing.T) {
				st, outbox := b.newFunc(t)
				sess := New()
				require.NoError(t, st.AddSession(ctx, sess))

				msg1 := &Message{InputOrigin: InputOriginUser, Message: chat.Message{Role: chat.MessageRoleUser, Content: "first"}}
				msg2 := &Message{InputOrigin: InputOriginUser, Message: chat.Message{Role: chat.MessageRoleUser, Content: "second"}}
				id1, err := st.AddMessage(ctx, sess.ID, msg1)
				require.NoError(t, err)
				id2, err := st.AddMessage(ctx, sess.ID, msg2)
				require.NoError(t, err)

				ref1 := RecallSourceRef{SessionID: sess.ID, MessageID: id1, ContentHash: RecallMessageContentHash(msg1), Revision: 1}
				ref2 := RecallSourceRef{SessionID: sess.ID, MessageID: id2, ContentHash: RecallMessageContentHash(msg2), Revision: 1}

				require.NoError(t, outbox.EnqueueRecallJobs(ctx, []RecallWorkDescriptor{
					{JobID: "idx-1", ScopeKey: "scope-1", SessionID: sess.ID, Kind: RecallJobKindIndex, MetadataJSON: `{"k":"v1"}`, SourceRefs: []RecallSourceRef{ref1}},
					{JobID: "idx-2", ScopeKey: "scope-1", SessionID: sess.ID, Kind: RecallJobKindIndex, MetadataJSON: `{"k":"v2"}`, SourceRefs: []RecallSourceRef{ref2}},
				}))

				// Editing msg1 invalidates idx-1, derives a deterministic edit job, and leaves idx-2 pending.
				edited1 := &Message{InputOrigin: InputOriginUser, Message: chat.Message{Role: chat.MessageRoleUser, Content: "first edited"}}
				require.NoError(t, st.UpdateMessage(ctx, sess.ID, id1, edited1))

				// Old ref1 no longer validates.
				ok, err := outbox.ValidateRecallSource(ctx, ref1)
				require.NoError(t, err)
				assert.False(t, ok)

				jobs, err := outbox.ListRecallJobs(ctx, "scope-1", sess.ID, "")
				require.NoError(t, err)
				var invalidatedCount, pendingIndex2Count, pendingEditCount int
				var editJob RecallJob
				for _, j := range jobs {
					switch {
					case j.JobID == "idx-1" && j.Status == RecallJobStatusInvalidated:
						invalidatedCount++
					case j.JobID == "idx-2" && j.Status == RecallJobStatusPending:
						pendingIndex2Count++
					case j.Kind == RecallJobKindEdit && j.Status == RecallJobStatusPending:
						pendingEditCount++
						editJob = j
					}
				}
				assert.Equal(t, 1, invalidatedCount)
				assert.Equal(t, 1, pendingIndex2Count, "independent job idx-2 must not be invalidated")
				assert.Equal(t, 1, pendingEditCount)
				assert.JSONEq(t, `{"k":"v1"}`, editJob.MetadataJSON)
				require.Len(t, editJob.SourceRefs, 1)
				assert.Equal(t, int64(2), editJob.SourceRefs[0].Revision)
				assert.Equal(t, RecallMessageContentHash(edited1), editJob.SourceRefs[0].ContentHash)

				// Now edit msg1 so its provenance becomes private (agent origin): cannot validate or read!
				privateMsg := &Message{InputOrigin: InputOriginAgent, Message: chat.Message{Role: chat.MessageRoleUser, Content: "internal agent note"}}
				require.NoError(t, st.UpdateMessage(ctx, sess.ID, id1, privateMsg))

				ok, err = outbox.ValidateRecallSource(ctx, editJob.SourceRefs[0])
				require.NoError(t, err)
				assert.False(t, ok, "message edited to private provenance must not validate")

				_, err = outbox.ReadRecallSources(ctx, editJob)
				require.ErrorIs(t, err, ErrRecallSourceStale)

				val, err := outbox.RevalidateRecallJob(ctx, editJob)
				require.NoError(t, err)
				assert.False(t, val.Valid)
				assert.Equal(t, []int64{id1}, val.ChangedIDs)
			})

			t.Run("delete session invalidates index jobs and enqueues scoped delete jobs preserving metadata", func(t *testing.T) {
				st, outbox := b.newFunc(t)
				sess := New()
				require.NoError(t, st.AddSession(ctx, sess))
				msg := &Message{InputOrigin: InputOriginUser, Message: chat.Message{Role: chat.MessageRoleUser, Content: "to be deleted"}}
				id, err := st.AddMessage(ctx, sess.ID, msg)
				require.NoError(t, err)

				require.NoError(t, outbox.EnqueueRecallJobs(ctx, []RecallWorkDescriptor{
					{JobID: "idx-s1", ScopeKey: "scope-1", SessionID: sess.ID, Kind: RecallJobKindIndex, MetadataJSON: `{"m":1}`, SourceRefs: []RecallSourceRef{{SessionID: sess.ID, MessageID: id, ContentHash: RecallMessageContentHash(msg)}}},
					{JobID: "idx-s2", ScopeKey: "scope-2", SessionID: sess.ID, Kind: RecallJobKindIndex, MetadataJSON: `{"m":2}`, SourceRefs: []RecallSourceRef{{SessionID: sess.ID, MessageID: id, ContentHash: RecallMessageContentHash(msg)}}},
				}))

				require.NoError(t, st.DeleteSession(ctx, sess.ID))

				// Both index jobs are invalidated; each scope gets a unique pending delete job with preserved metadata.
				s1Deletes, err := outbox.ListRecallJobs(ctx, "scope-1", sess.ID, RecallJobStatusPending)
				require.NoError(t, err)
				require.Len(t, s1Deletes, 1)
				assert.Equal(t, RecallJobKindDelete, s1Deletes[0].Kind)
				assert.JSONEq(t, `{"m":1}`, s1Deletes[0].MetadataJSON)

				s2Deletes, err := outbox.ListRecallJobs(ctx, "scope-2", sess.ID, RecallJobStatusPending)
				require.NoError(t, err)
				require.Len(t, s2Deletes, 1)
				assert.Equal(t, RecallJobKindDelete, s2Deletes[0].Kind)
				assert.JSONEq(t, `{"m":2}`, s2Deletes[0].MetadataJSON)
			})

			t.Run("head-of-line per (scope,session) with multi-session parallelism", func(t *testing.T) {
				st, outbox := b.newFunc(t)
				s1 := New()
				s2 := New()
				require.NoError(t, st.AddSession(ctx, s1))
				require.NoError(t, st.AddSession(ctx, s2))
				m1 := &Message{InputOrigin: InputOriginUser, Message: chat.Message{Role: chat.MessageRoleUser, Content: "s1 m1"}}
				m2 := &Message{InputOrigin: InputOriginUser, Message: chat.Message{Role: chat.MessageRoleUser, Content: "s1 m2"}}
				m3 := &Message{InputOrigin: InputOriginUser, Message: chat.Message{Role: chat.MessageRoleUser, Content: "s2 m1"}}
				id1, err := st.AddMessage(ctx, s1.ID, m1)
				require.NoError(t, err)
				id2, err := st.AddMessage(ctx, s1.ID, m2)
				require.NoError(t, err)
				id3, err := st.AddMessage(ctx, s2.ID, m3)
				require.NoError(t, err)

				require.NoError(t, outbox.EnqueueRecallJobs(ctx, []RecallWorkDescriptor{
					{JobID: "a-s1-first", ScopeKey: "scope-hol", SessionID: s1.ID, Kind: RecallJobKindIndex, SourceRefs: []RecallSourceRef{{SessionID: s1.ID, MessageID: id1, ContentHash: RecallMessageContentHash(m1)}}},
					{JobID: "b-s1-second", ScopeKey: "scope-hol", SessionID: s1.ID, Kind: RecallJobKindIndex, SourceRefs: []RecallSourceRef{{SessionID: s1.ID, MessageID: id2, ContentHash: RecallMessageContentHash(m2)}}},
					{JobID: "c-s2-first", ScopeKey: "scope-hol", SessionID: s2.ID, Kind: RecallJobKindIndex, SourceRefs: []RecallSourceRef{{SessionID: s2.ID, MessageID: id3, ContentHash: RecallMessageContentHash(m3)}}},
				}))

				t0 := time.Now().UTC().Add(time.Minute)
				// Claiming with Limit 10 claims head of s1 AND head of s2, never s1's second job.
				claimed, err := outbox.ClaimRecallJobs(ctx, RecallClaimOptions{
					ScopeKey: "scope-hol", WorkerID: "w1", LeaseDuration: 30 * time.Second, Limit: 10, Now: t0,
				})
				require.NoError(t, err)
				require.Len(t, claimed, 2)
				claimedIDs := []string{claimed[0].JobID, claimed[1].JobID}
				assert.ElementsMatch(t, []string{"a-s1-first", "c-s2-first"}, claimedIDs)

				// Put a-s1-first into backoff: b-s1-second MUST still be blocked behind it.
				var s1First RecallJob
				for _, j := range claimed {
					if j.JobID == "a-s1-first" {
						s1First = j
					}
				}
				require.NoError(t, outbox.RetryRecallJob(ctx, s1First.JobID, s1First.LeaseToken, RecallRetryOptions{
					Backoff: 20 * time.Second, LastError: "temporary", Now: t0.Add(time.Second),
				}))
				blocked, err := outbox.ClaimRecallJobs(ctx, RecallClaimOptions{
					ScopeKey: "scope-hol", WorkerID: "w2", Limit: 10, Now: t0.Add(5 * time.Second),
				})
				require.NoError(t, err)
				assert.Empty(t, blocked, "later same-session job must not bypass backed-off head-of-line job")

				// After backoff, a-s1-first is claimed and acked; only then is b-s1-second claimable.
				retryClaim, err := outbox.ClaimRecallJobs(ctx, RecallClaimOptions{
					ScopeKey: "scope-hol", WorkerID: "w2", Limit: 10, Now: t0.Add(25 * time.Second),
				})
				require.NoError(t, err)
				require.Len(t, retryClaim, 1)
				assert.Equal(t, "a-s1-first", retryClaim[0].JobID)
				require.NoError(t, outbox.AckRecallJob(ctx, retryClaim[0].JobID, retryClaim[0].LeaseToken, t0.Add(26*time.Second)))

				nextClaim, err := outbox.ClaimRecallJobs(ctx, RecallClaimOptions{
					ScopeKey: "scope-hol", WorkerID: "w2", Limit: 10, Now: t0.Add(27 * time.Second),
				})
				require.NoError(t, err)
				require.Len(t, nextClaim, 1)
				assert.Equal(t, "b-s1-second", nextClaim[0].JobID)
			})

			t.Run("edit hiding content emits remove job, later public edit upserts newer revision, and batch sibling is preserved", func(t *testing.T) {
				st, outbox := b.newFunc(t)
				sess := New()
				require.NoError(t, st.AddSession(ctx, sess))
				m1 := &Message{InputOrigin: InputOriginUser, Message: chat.Message{Role: chat.MessageRoleUser, Content: "batch msg 1"}}
				m2 := &Message{InputOrigin: InputOriginUser, Message: chat.Message{Role: chat.MessageRoleUser, Content: "batch msg 2"}}
				id1, err := st.AddMessage(ctx, sess.ID, m1)
				require.NoError(t, err)
				id2, err := st.AddMessage(ctx, sess.ID, m2)
				require.NoError(t, err)

				require.NoError(t, outbox.EnqueueRecallJobs(ctx, []RecallWorkDescriptor{{
					JobID: "batch-1", ScopeKey: "scope-rem", SessionID: sess.ID, Kind: RecallJobKindIndex, MetadataJSON: `{"b":1}`,
					SourceRefs: []RecallSourceRef{
						{SessionID: sess.ID, MessageID: id1, ContentHash: RecallMessageContentHash(m1), Revision: 1},
						{SessionID: sess.ID, MessageID: id2, ContentHash: RecallMessageContentHash(m2), Revision: 1},
					},
				}}))

				// Hide m1 by making it implicit: batch-1 is invalidated, m2 is preserved in a remaining index job, and m1 gets a payload-free remove job.
				hidden := &Message{InputOrigin: InputOriginUser, Implicit: true, Message: chat.Message{Role: chat.MessageRoleUser, Content: "now hidden"}}
				require.NoError(t, st.UpdateMessage(ctx, sess.ID, id1, hidden))

				pending, err := outbox.ListRecallJobs(ctx, "scope-rem", sess.ID, RecallJobStatusPending)
				require.NoError(t, err)
				var remJob, siblingIdxJob RecallJob
				for _, j := range pending {
					switch j.Kind {
					case RecallJobKindRemove:
						remJob = j
					case RecallJobKindIndex:
						siblingIdxJob = j
					}
				}
				require.Equal(t, RecallJobKindRemove, remJob.Kind)
				assert.JSONEq(t, `{"b":1}`, remJob.MetadataJSON)
				require.Len(t, remJob.SourceRefs, 1)
				assert.Equal(t, id1, remJob.SourceRefs[0].MessageID)
				assert.Empty(t, remJob.SourceRefs[0].ContentHash)
				assert.Equal(t, int64(2), remJob.SourceRefs[0].Revision)

				require.Equal(t, RecallJobKindIndex, siblingIdxJob.Kind)
				require.Len(t, siblingIdxJob.SourceRefs, 1)
				assert.Equal(t, id2, siblingIdxJob.SourceRefs[0].MessageID)

				// Later public edit of m1 upserts a newer revision (rev 3) edit job.
				publicAgain := &Message{InputOrigin: InputOriginUser, Message: chat.Message{Role: chat.MessageRoleUser, Content: "public again"}}
				require.NoError(t, st.UpdateMessage(ctx, sess.ID, id1, publicAgain))

				pending2, err := outbox.ListRecallJobs(ctx, "scope-rem", sess.ID, RecallJobStatusPending)
				require.NoError(t, err)
				var editJob RecallJob
				for _, j := range pending2 {
					if j.Kind == RecallJobKindEdit {
						editJob = j
					}
				}
				require.Equal(t, RecallJobKindEdit, editJob.Kind)
				require.Len(t, editJob.SourceRefs, 1)
				assert.Equal(t, int64(3), editJob.SourceRefs[0].Revision)
				assert.Equal(t, RecallMessageContentHash(publicAgain), editJob.SourceRefs[0].ContentHash)
			})
		})
	}
}

func TestRecallOutboxSQLite_CrashRecoveryAcrossReopen(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "recall_crash.db")

	raw1, err := newSQLiteStoreForTest(t, dbPath)
	require.NoError(t, err)
	st1 := raw1.(*SQLiteSessionStore)

	sess := New(WithTitle("Before Crash"))
	require.NoError(t, st1.AddSession(ctx, sess))
	msg := &Message{InputOrigin: InputOriginUser, Message: chat.Message{Role: chat.MessageRoleUser, Content: "durable across crash"}}
	msgID, err := st1.AddMessage(ctx, sess.ID, msg)
	require.NoError(t, err)

	require.NoError(t, st1.SettleSessionWithRecall(ctx, sess, []RecallWorkDescriptor{{
		JobID:     "crash-job-1",
		ScopeKey:  "scope-crash",
		SessionID: sess.ID,
		Kind:      RecallJobKindIndex,
		SourceRefs: []RecallSourceRef{{
			SessionID:   sess.ID,
			MessageID:   msgID,
			ContentHash: RecallMessageContentHash(msg),
		}},
	}}))
	require.NoError(t, st1.Close())

	// Reopen DB in a fresh store instance (simulating process restart).
	raw2, err := newSQLiteStoreForTest(t, dbPath)
	require.NoError(t, err)
	st2 := raw2.(*SQLiteSessionStore)
	t.Cleanup(func() { _ = st2.Close() })

	claimed, err := st2.ClaimRecallJobs(ctx, RecallClaimOptions{
		ScopeKey: "scope-crash",
		WorkerID: "recovered-worker",
		Now:      time.Now().UTC().Add(time.Minute),
	})
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	assert.Equal(t, "crash-job-1", claimed[0].JobID)

	msgs, err := st2.ReadRecallSources(ctx, claimed[0])
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Equal(t, "durable across crash", msgs[0].Text)
}
