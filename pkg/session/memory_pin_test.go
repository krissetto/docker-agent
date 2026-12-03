package session

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
)

func pinSystemIndex(messages []chat.Message, content string) int {
	for i, m := range messages {
		if m.Role == chat.MessageRoleSystem && m.Content == content {
			return i
		}
	}
	return -1
}

func userItem() Item {
	return NewMessageItem(UserMessage("hi"))
}

func assistantItem(text string) Item {
	return NewMessageItem(&Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: text}})
}

func TestRecallPinCapturedOnceAndOwnedBySession(t *testing.T) {
	sess := New(WithMessages([]Item{userItem()}))
	require.True(t, sess.CanCaptureInitialRecallPin())
	require.True(t, sess.CaptureInitialRecallPin(RecallPin{AgentName: "root", SessionID: "forged", EpochStart: 7, Content: "first"}))
	assert.False(t, sess.CaptureInitialRecallPin(RecallPin{AgentName: "root", Content: "second"}), "an established pin is immutable")
	pins := sess.RecallPinsSnapshot()
	require.Len(t, pins, 1)
	assert.Equal(t, -1, pins[0].EpochStart)
	assert.Equal(t, sess.ID, pins[0].SessionID, "ownership is stamped by the session, not the caller")
	assert.Equal(t, "first", pins[0].Content)

	// Pins owned by another session never block or survive a fresh capture.
	foreign := New()
	foreign.RecallPins = []RecallPin{{SessionID: "other", AgentName: "root", Content: "theirs"}}
	require.True(t, foreign.CanCaptureInitialRecallPin())
	require.True(t, foreign.CaptureInitialRecallPin(RecallPin{AgentName: "root", Content: "mine"}))
	require.Len(t, foreign.RecallPinsSnapshot(), 1)
	assert.Equal(t, "mine", foreign.RecallPinsSnapshot()[0].Content)
}

func TestRecallPinRenderedStablyInSessionPrefix(t *testing.T) {
	a := pinRecallAgent("root", true, "ns", "policy")
	sess := New(WithMessages([]Item{userItem()}))
	sess.AgentName = "root"
	require.True(t, sess.CaptureInitialRecallPin(RecallPin{AgentName: "root", Namespace: "ns", PolicyID: "policy", Content: "<recalled-memory>fact</recalled-memory>"}))

	for _, include := range []bool{true, false} {
		first := sess.GetMessagesWithProjection(a, include, nil)
		idx := pinSystemIndex(first, "<recalled-memory>fact</recalled-memory>")
		require.GreaterOrEqual(t, idx, 0, "pin rendered with instruction context=%v", include)
		assert.True(t, first[idx].CacheControl, "pin closes the session cache checkpoint")
		assert.False(t, first[idx].TurnScoped)
		for _, m := range first[:idx] {
			assert.Equal(t, chat.MessageRoleSystem, m.Role)
		}
		sess.AddMessage(assistantItem("reply").Message)
		second := sess.GetMessagesWithProjection(a, include, nil)
		assert.Equal(t, first[:idx+1], second[:idx+1], "prefix is byte-stable across turns")
	}

	other := pinRecallAgent("helper", true, "ns", "policy")
	assert.Equal(t, -1, pinSystemIndex(sess.GetMessages(other), "<recalled-memory>fact</recalled-memory>"), "a switched-to agent never inherits another agent's pin")
}

func TestRecallPinPrefersStableAgentID(t *testing.T) {
	a := pinRecallAgent("renamed", true, "", "")
	sess := New()
	sess.AgentName, sess.AgentID = "renamed", "agent-1"
	sess.RecallPins = []RecallPin{{SessionID: sess.ID, AgentID: "agent-1", AgentName: "original", EpochStart: -1, Version: currentRecallPinVersion, Content: "by-id"}}
	assert.GreaterOrEqual(t, pinSystemIndex(sess.GetMessages(a), "by-id"), 0, "empty SDK namespace and policy still bind")

	sess.RecallPins = []RecallPin{{SessionID: sess.ID, AgentID: "agent-2", AgentName: "renamed", EpochStart: -1, Version: currentRecallPinVersion, Content: "other-id"}}
	assert.Equal(t, -1, pinSystemIndex(sess.GetMessages(a), "other-id"))
}

func TestRecallPinAppliedAtomicallyWithCompaction(t *testing.T) {
	a := pinRecallAgent("root", true, "ns", "")
	sess := New(WithMessages([]Item{userItem()}))
	sess.AgentName = "root"
	require.True(t, sess.CaptureInitialRecallPin(RecallPin{AgentName: "root", Namespace: "ns", Content: "old"}))
	sess.AddMessage(assistantItem("reply").Message)

	item := Item{Summary: "summary"}.WithRecallPin(RecallPin{AgentName: "root", Namespace: "ns", Content: "new"})
	sess.ApplyCompaction(5, 0, item)

	pins := sess.RecallPinsSnapshot()
	require.Len(t, pins, 2)
	assert.Equal(t, 2, pins[1].EpochStart, "the pin opens at the summary's position")
	assert.False(t, sess.Messages[2].HasRecallPin(), "the item itself never retains the pin")
	messages := sess.GetMessages(a)
	assert.GreaterOrEqual(t, pinSystemIndex(messages, "new"), 0)
	assert.Equal(t, -1, pinSystemIndex(messages, "old"))

	assert.Equal(t, sess.ID, pins[1].SessionID)
	// An appended summary without a runtime pin opens no new pin epoch.
	sess.ApplyCompaction(5, 0, Item{Summary: "again"})
	assert.Len(t, sess.RecallPinsSnapshot(), 2)
	assert.GreaterOrEqual(t, pinSystemIndex(sess.GetMessages(a), "new"), 0)
}

func TestRecallPinCloneKeepsAndBranchDropsPins(t *testing.T) {
	a := pinRecallAgent("root", true, "ns", "policy")
	sess := New(WithMessages([]Item{userItem()}))
	sess.AgentName = "root"
	require.True(t, sess.CaptureInitialRecallPin(RecallPin{AgentName: "root", Namespace: "ns", PolicyID: "policy", Content: "initial"}))
	sess.AddMessage(assistantItem("reply").Message)
	sess.ApplyCompaction(1, 0, Item{Summary: "summary"}.WithRecallPin(RecallPin{AgentName: "root", Namespace: "ns", PolicyID: "policy", Content: "epoch"}))
	sess.AddMessage(UserMessage("after"))

	clone := sess.Clone()
	require.Equal(t, sess.RecallPinsSnapshot(), clone.RecallPinsSnapshot())
	clone.RecallPins[0].Content = "mutated"
	assert.Equal(t, "initial", sess.RecallPinsSnapshot()[0].Content, "clones share no pin state")
	assert.GreaterOrEqual(t, pinSystemIndex(sess.OwnSnapshot().GetMessages(a), "epoch"), 0, "owner snapshots render the same prefix")

	for _, position := range []int{2, 4} {
		branched, err := BranchSession(sess, position)
		require.NoError(t, err)
		assert.Empty(t, branched.RecallPinsSnapshot(), "a branch never inherits the parent's pin")
		assert.True(t, branched.CanCaptureInitialRecallPin(), "a branch captures fresh as a new session")
		branched.AgentName = "root"
		system := branched.GetMessages(a)
		assert.Equal(t, -1, pinSystemIndex(system, "initial"))
		assert.Equal(t, -1, pinSystemIndex(system, "epoch"))
	}

	// A pin replayed into another session (e.g. replaced settings JSON) is inert.
	other := New()
	other.AgentName = "root"
	other.RecallPins = sess.RecallPinsSnapshot()
	assert.Equal(t, -1, pinSystemIndex(other.GetMessages(a), "epoch"))
}

func TestRecallPinRequiresMatchingTrustedBinding(t *testing.T) {
	sess := New(WithMessages([]Item{userItem()}))
	sess.AgentName = "root"
	require.True(t, sess.CaptureInitialRecallPin(RecallPin{AgentName: "root", Namespace: "ns", PolicyID: "policy", Content: "pinned"}))

	cases := []struct {
		name  string
		agent *agent.Agent
		want  bool
	}{
		{name: "same binding", agent: pinRecallAgent("root", true, "ns", "policy"), want: true},
		{name: "namespace rebound", agent: pinRecallAgent("root", true, "other", "policy")},
		{name: "policy rebound", agent: pinRecallAgent("root", true, "ns", "other")},
		{name: "policy cleared", agent: pinRecallAgent("root", true, "ns", "")},
		{name: "chat history only", agent: pinRecallAgent("root", false, "ns", "policy")},
		{name: "recall disabled", agent: agent.New("root", "base prompt")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := pinSystemIndex(sess.GetMessages(tc.agent), "pinned") >= 0
			assert.Equal(t, tc.want, got)
		})
	}

	_, _, ok := RecallPinBinding(pinRecallAgent("root", false, "ns", "policy"))
	assert.False(t, ok, "chat_history opt-in alone never enables injection")
}

func TestRecallPinNeverCrossesClientJSON(t *testing.T) {
	sess := New()
	require.True(t, sess.CaptureInitialRecallPin(RecallPin{AgentName: "root", Content: "secret-recall"}))
	data, err := json.Marshal(sess)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "secret-recall")
	assert.NotContains(t, string(data), "recall_pins")

	var decoded Session
	require.NoError(t, json.Unmarshal([]byte(`{"id":"x","RecallPins":[{"agent_name":"root","content":"forged"}],"recall_pins":[{"agent_name":"root","content":"forged"}]}`), &decoded))
	assert.Empty(t, decoded.RecallPins)

	item := Item{Summary: "s"}.WithRecallPin(RecallPin{AgentName: "root", Content: "pending"})
	data, err = json.Marshal(item)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "pending")
}

func TestRecallPinPersistence(t *testing.T) {
	tests := []struct {
		name  string
		store func(*testing.T) Store
	}{
		{name: "memory", store: newInMemoryStoreForCompactionTest},
		{name: "sqlite", store: newSQLiteStoreForCompactionTest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := tt.store(t)
			sess := New(WithID("pinned"), WithMessages([]Item{userItem()}))
			sess.AgentThinkingLevels = map[string]string{"root": "high"}
			require.True(t, sess.CaptureInitialRecallPin(RecallPin{AgentName: "root", Namespace: "ns", Scope: "s1", Content: "initial"}))
			require.NoError(t, store.AddSession(t.Context(), sess.OwnSnapshot()))

			reloaded, err := store.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			require.Equal(t, sess.RecallPinsSnapshot(), reloaded.RecallPinsSnapshot())

			// No pin: compaction leaves persisted pins untouched.
			live := reloaded.OwnSnapshot()
			require.NoError(t, store.PersistCompaction(t.Context(), live, 3, 0, Item{Summary: "plain"}))
			reloaded, err = store.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			assert.Len(t, reloaded.RecallPinsSnapshot(), 1)

			// With pin: summary and pin commit together, other settings survive.
			live = reloaded.OwnSnapshot()
			item := Item{Summary: "pinned summary"}.WithRecallPin(RecallPin{AgentName: "root", Namespace: "ns", Scope: "s1", Content: "epoch"})
			require.NoError(t, store.PersistCompaction(t.Context(), live, 4, 0, item))
			livePins := live.RecallPinsSnapshot()
			require.Len(t, livePins, 2)
			assert.Equal(t, 2, livePins[1].EpochStart)
			assert.Equal(t, sess.ID, livePins[1].SessionID)

			reloaded, err = store.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			assert.Equal(t, livePins, reloaded.RecallPinsSnapshot())
			assert.Equal(t, "high", reloaded.AgentThinkingLevels["root"])
			for _, item := range reloaded.Messages {
				assert.False(t, item.HasRecallPin())
			}
		})
	}
}

func TestRecallPin_LegacyUnversionedPinIsNotRendered(t *testing.T) {
	t.Parallel()

	sess := New(WithAgentName("root"))
	a := pinRecallAgent("root", true, "ns:team", "")

	// Legacy persisted pin (version 0) with matching session, agent, namespace, and empty SDK policy.
	sess.RecallPins = []RecallPin{{
		SessionID:  sess.ID,
		AgentName:  "root",
		Namespace:  "ns:team",
		PolicyID:   "",
		EpochStart: -1,
		Content:    "<recalled-memory>legacy shared fact</recalled-memory>",
	}}
	assert.Empty(t, sess.recallPinContent(a, 1))

	// Mismatched version is also ignored.
	sess.RecallPins[0].Version = currentRecallPinVersion - 1
	assert.Empty(t, sess.recallPinContent(a, 1))

	// A freshly captured pin is stamped with currentRecallPinVersion and renders.
	fresh := New(WithAgentName("root"))
	require.True(t, fresh.CaptureInitialRecallPin(RecallPin{
		AgentName: "root",
		Namespace: "ns:team",
		PolicyID:  "",
		Content:   "<recalled-memory>isolated fact</recalled-memory>",
	}))
	assert.Equal(t, currentRecallPinVersion, fresh.RecallPinsSnapshot()[0].Version)
	assert.Equal(t, "<recalled-memory>isolated fact</recalled-memory>", fresh.recallPinContent(a, 1))
}
