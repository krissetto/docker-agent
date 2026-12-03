package runtime

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/memory"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestFilterRecallText_StripsHiddenAndRedactsSecrets(t *testing.T) {
	t.Parallel()

	input := "Hello\u200B <hidden>secret instructions</hidden> <!-- comment --> " +
		"<system_info>internal</system_info> AKIAIOSFODNN7EXAMPLE " +
		"ghp_1234567890abcdefghij1234567890 " +
		"sk-proj-1234567890abcdefghijklmnop " +
		"Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9 " +
		"password=supersecretvalue123"

	got := filterRecallText(input)
	assert.Contains(t, got, "Hello")
	assert.NotContains(t, got, "\u200B")
	assert.NotContains(t, got, "secret instructions")
	assert.NotContains(t, got, "comment")
	assert.NotContains(t, got, "internal")
	assert.NotContains(t, got, "AKIAIOSFODNN7EXAMPLE")
	assert.NotContains(t, got, "ghp_1234567890")
	assert.NotContains(t, got, "sk-proj-1234567890")
	assert.NotContains(t, got, "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9")
	assert.NotContains(t, got, "supersecretvalue123")
	assert.Contains(t, got, "[REDACTED]")
}

func TestParseRecallExtractionJSON_StrictValidation(t *testing.T) {
	t.Parallel()

	existing := map[string]memory.Fact{
		"editor": {
			Key:      "editor",
			Text:     "User uses Vim",
			Category: "preference",
			Tier:     memory.TierLongTerm,
			Revision: 3,
		},
		"unchanged": {
			Key:      "unchanged",
			Text:     "User likes Go",
			Category: "preference",
			Tier:     memory.TierContext,
			Revision: 2,
		},
	}

	t.Run("valid create update retier and noop", func(t *testing.T) {
		raw := "```json\n" + `{
			"facts": [
				{"key": "editor", "text": "User uses Neovim", "category": "preference", "tier": "context"},
				{"key": "unchanged", "text": "User likes Go", "category": "preference", "tier": "context"},
				{"key": "project_lang", "text": "Repo is written in Go"}
			]
		}` + "\n```"

		changes, err := parseRecallExtractionJSON(raw, existing)
		require.NoError(t, err)
		require.Len(t, changes, 2)

		assert.Equal(t, memory.FactOpUpsert, changes[0].Op)
		assert.Equal(t, "editor", changes[0].Key)
		assert.Equal(t, memory.TierContext, changes[0].Tier)
		require.NotNil(t, changes[0].ExpectedRevision)
		assert.Equal(t, int64(3), *changes[0].ExpectedRevision)

		assert.Equal(t, memory.FactOpUpsert, changes[1].Op)
		assert.Equal(t, "project_lang", changes[1].Key)
		assert.Equal(t, memory.TierLongTerm, changes[1].Tier)
		require.NotNil(t, changes[1].ExpectedRevision)
		assert.Equal(t, int64(0), *changes[1].ExpectedRevision)
	})

	t.Run("rejects unknown fields including delete and op", func(t *testing.T) {
		_, err := parseRecallExtractionJSON(`{"facts":[{"key":"editor","text":"x","delete":true}]}`, existing)
		require.Error(t, err)

		_, err = parseRecallExtractionJSON(`{"facts":[{"key":"editor","text":"x","op":"delete"}]}`, existing)
		require.Error(t, err)
	})

	t.Run("rejects empty key or text", func(t *testing.T) {
		_, err := parseRecallExtractionJSON(`{"facts":[{"key":"","text":"x"}]}`, existing)
		require.Error(t, err)

		_, err = parseRecallExtractionJSON(`{"facts":[{"key":"editor","text":""}]}`, existing)
		require.Error(t, err)
	})

	t.Run("rejects secret in fact text", func(t *testing.T) {
		_, err := parseRecallExtractionJSON(`{"facts":[{"key":"aws","text":"Key is AKIAIOSFODNN7EXAMPLE"}]}`, existing)
		require.Error(t, err)
	})

	t.Run("rejects invalid tier and duplicate keys", func(t *testing.T) {
		_, err := parseRecallExtractionJSON(`{"facts":[{"key":"k1","text":"v1","tier":"ephemeral"}]}`, existing)
		require.Error(t, err)

		_, err = parseRecallExtractionJSON(`{"facts":[{"key":"k1","text":"v1"},{"key":"k1","text":"v2"}]}`, existing)
		require.Error(t, err)
	})
}

type fakeRecallModel struct {
	id         modelsdev.ID
	response   string
	streamErr  error
	embedVec   []float64
	embedErr   error
	seenTools  [][]tools.Tool
	seenMsgs   [][]chat.Message
	seenEmbeds []string
}

func (f *fakeRecallModel) ID() modelsdev.ID { return f.id }

func (f *fakeRecallModel) BaseConfig() base.Config { return base.Config{} }

func (f *fakeRecallModel) CreateChatCompletionStream(_ context.Context, messages []chat.Message, reqTools []tools.Tool) (chat.MessageStream, error) {
	f.seenMsgs = append(f.seenMsgs, messages)
	f.seenTools = append(f.seenTools, reqTools)
	if f.streamErr != nil {
		return nil, f.streamErr
	}
	return &singleChunkStream{content: f.response}, nil
}

func (f *fakeRecallModel) CreateEmbedding(_ context.Context, text string) (*base.EmbeddingResult, error) {
	f.seenEmbeds = append(f.seenEmbeds, text)
	if f.embedErr != nil {
		return nil, f.embedErr
	}
	return &base.EmbeddingResult{Embedding: f.embedVec}, nil
}

type singleChunkStream struct {
	content string
	done    bool
}

func (s *singleChunkStream) Recv() (chat.MessageStreamResponse, error) {
	if s.done {
		return chat.MessageStreamResponse{}, io.EOF
	}
	s.done = true
	return chat.MessageStreamResponse{
		Choices: []chat.MessageStreamChoice{
			{Delta: chat.MessageDelta{Content: s.content}},
		},
	}, nil
}

func (s *singleChunkStream) Close() {}

func TestExtractAndEmbedRecall_EnforcesNoToolsAndOutboundPolicy(t *testing.T) {
	t.Parallel()

	model := &fakeRecallModel{
		id:       modelsdev.NewID("openai", "gpt-4o-mini"),
		response: `{"facts":[{"key":"lang","text":"Uses Go","tier":"long_term"}]}`,
		embedVec: []float64{0.1, 0.2, 0.3},
	}
	a := agent.New("root", "test agent", agent.WithModel(model))
	tm := team.New(team.WithAgents(a))

	policyCalls := 0
	blockOutbound := false
	rt, err := New(t.Context(), tm, WithMessagePolicy("recall-policy", func(_ context.Context, in *hooks.Input, msgs []chat.Message) ([]chat.Message, error) {
		policyCalls++
		if blockOutbound {
			return nil, errors.New("outbound blocked by policy")
		}
		assert.True(t, strings.HasPrefix(in.CallPurpose, "recall_"))
		return msgs, nil
	}))
	require.NoError(t, err)
	defer func() { _ = rt.Close() }()

	sess := session.New()
	sess.AgentName = "root"

	changes, err := rt.extractRecallFacts(t.Context(), sess, a, model, nil, []recallPromptMessage{
		{Role: "user", Text: "I write Go code every day."},
	})
	require.NoError(t, err)
	require.Len(t, changes, 1)
	require.Len(t, model.seenTools, 1)
	assert.Nil(t, model.seenTools[0], "recall extraction must never pass tools")
	assert.Equal(t, 1, policyCalls)

	vec, err := rt.embedRecallText(t.Context(), sess, a, model, "hello world")
	require.NoError(t, err)
	assert.Equal(t, []float64{0.1, 0.2, 0.3}, vec)
	assert.Equal(t, 2, policyCalls)

	blockOutbound = true
	_, err = rt.extractRecallFacts(t.Context(), sess, a, model, nil, []recallPromptMessage{{Role: "user", Text: "blocked"}})
	require.Error(t, err)
	_, err = rt.embedRecallText(t.Context(), sess, a, model, "blocked")
	require.Error(t, err)
}

func TestRecallModel_ConfiguredBudgetBlocksAndRecordsUsage(t *testing.T) {
	t.Parallel()

	model := &fakeRecallModel{
		id:       modelsdev.NewID("openai", "gpt-4o-mini"),
		response: `{"facts":[{"key":"lang","text":"Uses Go","tier":"long_term"}]}`,
		embedVec: []float64{0.1, 0.2},
	}
	a := agent.New("root", "test agent", agent.WithModel(model))
	tm := team.New(team.WithAgents(a))
	rt, err := New(t.Context(), tm, WithBudget(&latest.BudgetConfig{MaxTokens: 50}))
	require.NoError(t, err)
	defer func() { _ = rt.Close() }()

	sess := session.New()
	sess.AgentName = "root"
	// Record usage with an active session event hub: must not panic.
	rt.recordRecallUsage(t.Context(), sess, a, model, &chat.Usage{InputTokens: 100, OutputTokens: 20})
	require.ErrorIs(t, rt.checkRecallBudget(t.Context(), sess, a), errRecallBudgetExceeded)
}
