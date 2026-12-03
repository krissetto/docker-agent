package kit_test

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xeipuuv/gojsonschema"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
)

func TestHackerspaceRecallConfig(t *testing.T) {
	cfg, err := config.Load(t.Context(), config.NewFileSource(kitPath(t, "hackerspace.yaml")))
	require.NoError(t, err)
	assert.Equal(t, latest.Version, cfg.Version)

	extractionModel, ok := cfg.Models["haiku"]
	require.True(t, ok, "recall extraction_model 'haiku' must exist in models")
	assert.Equal(t, "anthropic", extractionModel.Provider)
	assert.Equal(t, "claude-haiku-5-5", extractionModel.Model)

	embeddingModel, ok := cfg.Models["embeddings"]
	require.True(t, ok, "recall embedding_model 'embeddings' must exist in models")
	assert.Equal(t, "openai", embeddingModel.Provider)
	assert.Equal(t, "text-embedding-3-small", embeddingModel.Model)

	for _, a := range cfg.Agents {
		t.Run(a.Name, func(t *testing.T) {
			tiered := slices.Contains([]string{"root", "orchestrator", "dev-team"}, a.Name)
			var count int
			for _, ts := range a.Toolsets {
				if ts.Type == "chat_history" {
					count++
					assert.Equal(t, tiered, ts.CrossThread)
				}
			}
			assert.Equal(t, 1, count)
			assert.Equal(t, tiered, hasToolset(a, "memory_recall"))
			if !tiered {
				assert.Nil(t, a.Recall)
				return
			}
			require.NotNil(t, a.Recall)
			assert.Equal(t, "haiku", a.Recall.ExtractionModel)
			assert.Equal(t, "embeddings", a.Recall.EmbeddingModel)
			assert.Empty(t, a.Recall.Path, "use the default data-dir database")
			assert.Nil(t, a.Recall.IndexChatHistory)
		})
	}

	reqs := config.Requires(cfg)
	assert.Contains(t, reqs.Providers["anthropic"], "models.haiku")
	assert.Contains(t, reqs.Providers["openai"], "models.embeddings")
	assert.ElementsMatch(t, []string{"anthropic", "google", "openai"}, slices.Collect(maps.Keys(reqs.Providers)))
}

func TestHackerspaceRecallSchemaValidation(t *testing.T) {
	data, err := os.ReadFile(kitPath(t, "hackerspace.yaml"))
	require.NoError(t, err)

	var doc any
	require.NoError(t, yaml.Unmarshal(data, &doc))

	schemaPath := filepath.Join(filepath.Dir(kitPath(t, "hackerspace.yaml")), "..", "agent-schema.json")
	schema, err := os.ReadFile(schemaPath)
	require.NoError(t, err)

	result, err := gojsonschema.Validate(gojsonschema.NewBytesLoader(schema), gojsonschema.NewRawLoader(doc))
	require.NoError(t, err)
	require.True(t, result.Valid(), "hackerspace.yaml failed schema validation: %v", result.Errors())
}
