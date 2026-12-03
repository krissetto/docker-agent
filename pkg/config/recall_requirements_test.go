package config

import (
	"os"
	"testing"

	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/require"
	"github.com/xeipuuv/gojsonschema"

	"github.com/docker/docker-agent/pkg/config/latest"
)

func TestRecallAuxiliaryModelRequirements(t *testing.T) {
	cfg := &latest.Config{Agents: latest.Agents{{Name: "root", Model: "dmr/chat", Recall: &latest.RecallConfig{ExtractionModel: "openai/curator", EmbeddingModel: "google/embed"}}}}
	reqs := Requires(cfg)
	require.Contains(t, reqs.Providers["openai"], "agents.root.recall.extraction_model")
	require.Contains(t, reqs.Providers["google"], "agents.root.recall.embedding_model")
	cfg.Models = map[string]latest.ModelConfig{"encode": {FirstAvailable: []string{"dmr/embed"}}, "curate": {FirstAvailable: []string{"dmr/chat"}}, "unused": {FirstAvailable: []string{"dmr/unused"}}}
	cfg.Agents[0].Recall = &latest.RecallConfig{ExtractionModel: "curate", EmbeddingModel: "encode"}
	require.Equal(t, map[string]bool{"curate": true, "encode": true}, reachableFirstAvailableModels(cfg, map[string]bool{"curate": true, "encode": true, "unused": true}))
}

func TestTieredMemoryExample(t *testing.T) {
	data, err := os.ReadFile("testdata/tiered_memory.yaml")
	require.NoError(t, err)
	cfg, err := Load(t.Context(), NewBytesSource("tiered_memory.yaml", data))
	require.NoError(t, err)
	require.Len(t, cfg.Agents, 2)
	var doc any
	require.NoError(t, yaml.Unmarshal(data, &doc))
	schema, err := os.ReadFile(schemaFile)
	require.NoError(t, err)
	v, err := gojsonschema.Validate(gojsonschema.NewBytesLoader(schema), gojsonschema.NewRawLoader(doc))
	require.NoError(t, err)
	require.True(t, v.Valid(), "%v", v.Errors())
}
