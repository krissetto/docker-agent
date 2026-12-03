package latest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecallConfigValidation(t *testing.T) {
	t.Parallel()

	t.Run("valid recall and toolsets", func(t *testing.T) {
		t.Parallel()
		yamlData := []byte(`
version: "16"
agents:
  root:
    model: openai/gpt-4o
    instruction: test
    recall:
      path: ./recall.db
      extraction_model: openai/gpt-4o-mini
      embedding_model: openai/text-embedding-3-small
      index_chat_history: true
    toolsets:
      - type: chat_history
        cross_thread: true
      - type: memory_recall
`)
		cfg, err := parse(yamlData)
		require.NoError(t, err)
		require.NoError(t, cfg.Validate())
		require.NotNil(t, cfg.Agents[0].Recall)
		assert.Equal(t, "./recall.db", cfg.Agents[0].Recall.Path)
		assert.Equal(t, "openai/gpt-4o-mini", cfg.Agents[0].Recall.ExtractionModel)
		assert.Equal(t, "openai/text-embedding-3-small", cfg.Agents[0].Recall.EmbeddingModel)
		require.NotNil(t, cfg.Agents[0].Recall.IndexChatHistory)
		assert.True(t, *cfg.Agents[0].Recall.IndexChatHistory)
		assert.True(t, cfg.Agents[0].Toolsets[0].CrossThread)
	})

	t.Run("cross_thread rejected on non-chat_history toolset", func(t *testing.T) {
		t.Parallel()
		for _, typ := range []string{"memory_recall", "memory", "shell"} {
			cfg := Config{
				Agents: Agents{{
					Name:        "root",
					Model:       "openai/gpt-4o",
					Instruction: "test",
					Toolsets:    []Toolset{{Type: typ, CrossThread: true}},
				}},
			}
			err := cfg.Validate()
			require.Error(t, err, "type %q should reject cross_thread", typ)
			assert.Contains(t, err.Error(), "cross_thread can only be used with type 'chat_history'")
		}
	})

	t.Run("harness rejects recall block", func(t *testing.T) {
		t.Parallel()
		cfg := Config{
			Agents: Agents{{
				Name:    "root",
				Harness: &HarnessConfig{Type: "claude-code"},
				Recall:  &RecallConfig{Path: "./recall.db"},
			}},
		}
		err := cfg.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "recall cannot be used with a harness")
	})

	t.Run("harness rejects chat_history and memory_recall toolsets", func(t *testing.T) {
		t.Parallel()
		for _, typ := range []string{"chat_history", "memory_recall"} {
			cfg := Config{
				Agents: Agents{{
					Name:     "root",
					Harness:  &HarnessConfig{Type: "claude-code"},
					Toolsets: []Toolset{{Type: typ}},
				}},
			}
			err := cfg.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "cannot be used with a harness")
		}
	})
}
