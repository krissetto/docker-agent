package config

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
)

func TestGatherEnvVarsForRecallModels(t *testing.T) {
	t.Parallel()

	cfg := &latest.Config{
		Models: map[string]latest.ModelConfig{
			"extract": {
				Provider: "anthropic",
				Model:    "claude-haiku-4-5",
			},
		},
		Agents: latest.Agents{
			{
				Name:  "root",
				Model: "openai/gpt-4o",
				Recall: &latest.RecallConfig{
					ExtractionModel: "extract",
					EmbeddingModel:  "google/text-embedding-004",
				},
			},
		},
	}

	vars := GatherEnvVarsForModels(t.Context(), cfg, environment.NewEnvListProvider([]string{}))
	assert.Contains(t, vars, "ANTHROPIC_API_KEY")
	assert.Contains(t, vars, "GOOGLE_API_KEY")
}
