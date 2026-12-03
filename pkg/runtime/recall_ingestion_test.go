package runtime

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
)

func TestRecallGenerationAttribution(t *testing.T) {
	a := agent.New("root", "", agent.WithRecall(&agent.Recall{Namespace: "test", IndexChatHistory: true, ExtractionModel: &mockProvider{id: "test/extractor"}}))
	s := session.New(session.WithWorkingDir(t.TempDir()))
	c := &recallTurnCapture{agent: a, scope: recallScope(s, a), policy: recallPolicyID(a), rows: map[int64]struct{}{2: {}, 5: {}, 7: {}}}
	add := func(id int64, role chat.MessageRole, turn string, origin session.InputOrigin, pending bool) {
		t.Helper()
		s.AddMessage(&session.Message{ID: id, Message: chat.Message{Role: role, Content: "visible"}, TurnID: turn, InputOrigin: origin, Pending: pending})
	}
	add(1, chat.MessageRoleUser, "primary", session.InputOriginUser, false)
	add(2, chat.MessageRoleAssistant, "", "", false)
	add(3, chat.MessageRoleUser, "pending", session.InputOriginUser, true)
	add(4, chat.MessageRoleUser, "steer", session.InputOriginUser, false)
	add(5, chat.MessageRoleTool, "", "", false)
	add(6, chat.MessageRoleUser, "coordination", session.InputOriginAgent, false)
	add(7, chat.MessageRoleAssistant, "", "", false)
	add(8, chat.MessageRoleAssistant, "", "", false) // not acknowledged in this generation
	jobs := c.descriptors(session.ChildRecord{}, s, "primary", []string{"steer", "coordination"}, TurnCompleted)
	require.Len(t, jobs, 2)
	require.NotEqual(t, jobs[0].JobID, jobs[1].JobID)
	refs := func(j session.RecallWorkDescriptor) []int64 {
		var ids []int64
		for _, r := range j.SourceRefs {
			ids = append(ids, r.MessageID)
			require.NotEmpty(t, r.ContentHash)
		}
		return ids
	}
	require.Equal(t, []int64{1, 2, 7}, refs(jobs[0]))
	require.Equal(t, []int64{4, 2, 7}, refs(jobs[1]))
	require.Equal(t, jobs, c.descriptors(session.ChildRecord{}, s, "primary", []string{"steer", "coordination"}, TurnCompleted))
	failed := c.descriptors(session.ChildRecord{}, s, "primary", nil, TurnCanceled)
	require.Len(t, failed, 1)
	require.Equal(t, []int64{1}, refs(failed[0]))
	c.human, c.retry = true, true
	retry := c.descriptors(session.ChildRecord{}, s, "retry", nil, TurnCompleted)
	require.Len(t, retry, 1)
	require.Equal(t, []int64{2, 7}, refs(retry[0]))
	var meta recallJobMetadata
	require.NoError(t, json.Unmarshal([]byte(retry[0].MetadataJSON), &meta))
	require.False(t, meta.Extract)
	require.True(t, meta.Index)
}

func TestRecallScopesDoNotGrantImplicitWorkspaceAccess(t *testing.T) {
	agentFor := func(ns string) *agent.Agent {
		return agent.New("root", "", agent.WithRecall(&agent.Recall{Namespace: ns}))
	}
	a := agentFor("source-1")
	one, two := session.New(), session.New()
	require.False(t, recallCrossScope(one, a))
	require.NotEqual(t, recallScope(one, a), recallScope(two, a))
	one.WorkingDir = t.TempDir()
	two.WorkingDir = one.WorkingDir
	require.True(t, recallCrossScope(one, a))
	require.Equal(t, recallScope(one, a), recallScope(two, a))
	require.NotEqual(t, recallScope(one, a), recallScope(two, agentFor("other")))
	require.False(t, recallCrossScope(one, agentFor("")))
	two.WorkingDir = "relative/path"
	require.NotEqual(t, recallScope(one, a), recallScope(two, a))
}

func TestRecallLegacyBatchAndIDLessInput(t *testing.T) {
	a := agent.New("root", "", agent.WithRecall(&agent.Recall{Namespace: "test", IndexChatHistory: true}))
	s := session.New()
	var rows []session.Item
	input := func(id int64, logical, mode, turn string, implicit bool) *session.Message {
		return &session.Message{ID: id, InputOrigin: session.InputOriginUser, InputMode: mode, TurnID: turn, Implicit: implicit, Message: chat.Message{MessageID: logical, Role: chat.MessageRoleUser, Content: "visible"}}
	}
	for _, m := range []*session.Message{input(1, legacyRecallPrefix("old")+"0", "", "", false), input(2, legacyRecallPrefix("new")+"0", "", "", false), input(3, legacyRecallPrefix("new")+"1", "", "", false), input(4, "", "legacy_run", "new", true), input(5, "", "turn", "", false)} {
		rows = append(rows, session.NewMessageItem(m))
	}
	s.Messages = rows
	c := &recallTurnCapture{agent: a, scope: recallScope(s, a), policy: recallPolicyID(a)}
	desc := c.descriptors(session.ChildRecord{}, s, "new", nil, TurnCompleted)
	require.Len(t, desc, 1)
	require.Len(t, desc[0].SourceRefs, 2)
	require.EqualValues(t, 2, desc[0].SourceRefs[0].MessageID)
	require.EqualValues(t, 3, desc[0].SourceRefs[1].MessageID)
	c.rows = map[int64]struct{}{5: {}}
	desc = c.descriptors(session.ChildRecord{}, s, "", nil, TurnCompleted)
	require.Len(t, desc, 1)
	require.Len(t, desc[0].SourceRefs, 1)
	require.EqualValues(t, 5, desc[0].SourceRefs[0].MessageID)
}

func TestRecallRejectsIncompleteModelEnvelope(t *testing.T) {
	for _, raw := range []string{`null`, `{}`, `{"facts":null}`} {
		_, err := parseRecallExtractionJSON(raw, nil)
		require.Error(t, err)
	}
	_, err := parseRecallExtractionJSON(`{"facts":[]}`, nil)
	require.NoError(t, err)
}

func TestRecallFactScopeIsolatesAgentsWhileChatScopeStaysShared(t *testing.T) {
	t.Parallel()

	agentNamed := func(name, ns string) *agent.Agent {
		return agent.New(name, "", agent.WithRecall(&agent.Recall{Namespace: ns}))
	}

	wd := t.TempDir()
	s1 := session.New(session.WithWorkingDir(wd))
	s2 := session.New(session.WithWorkingDir(wd))

	root := agentNamed("root", "ns:team")
	orch := agentNamed("orchestrator", "ns:team")
	devTeam := agentNamed("dev-team", "ns:team")

	// Chat scope remains workspace-shared across agents and sessions.
	require.Equal(t, recallScope(s1, root), recallScope(s2, orch))
	require.Equal(t, recallScope(s1, root), recallScope(s2, devTeam))

	// Curated fact scope is strictly isolated per agent, yet stable across an agent's own sessions.
	require.Equal(t, recallFactScope(s1, root), recallFactScope(s2, root))
	require.NotEqual(t, recallFactScope(s1, root), recallFactScope(s1, orch))
	require.NotEqual(t, recallFactScope(s1, root), recallFactScope(s1, devTeam))
	require.NotEqual(t, recallFactScope(s1, orch), recallFactScope(s1, devTeam))

	// Fact scope never collides with legacy workspace chat scope.
	require.NotEqual(t, recallFactScope(s1, root), recallScope(s1, root))

	// Without cross-scope, fact scope falls back to thread-scoped per agent.
	noWD1 := session.New()
	noWD2 := session.New()
	require.NotEqual(t, recallFactScope(noWD1, root), recallFactScope(noWD2, root))
	require.NotEqual(t, recallFactScope(noWD1, root), recallFactScope(noWD1, orch))

	// Blank agent name fails closed.
	require.Empty(t, recallFactScope(s1, agentNamed("", "ns:team")))
}
