// Package recallmemory provides a metadata-only read-only toolset for recalling
// memories across context and long-term memory tiers. The runtime owns the
// execution handler.
package recallmemory

import (
	"context"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/docker/docker-agent/pkg/tools"
)

const (
	ToolNameRecallMemory = "recall_memory"

	TierContext  = "context"
	TierLongTerm = "long_term"
	TierAll      = "all"

	DefaultLimit = 10
	MaxLimit     = 50
)

// ToolSet advertises the recall_memory tool metadata and instructions.
type ToolSet struct{}

var (
	_ tools.ToolSet      = (*ToolSet)(nil)
	_ tools.Instructable = (*ToolSet)(nil)
)

// CreateToolSet builds the default memory_recall toolset.
func CreateToolSet() (tools.ToolSet, error) {
	return New(), nil
}

// New builds a memory_recall toolset.
func New() *ToolSet {
	return &ToolSet{}
}

// Instructions returns static usage guidance for the agent.
func (t *ToolSet) Instructions() string {
	return `## Memory Recall

Use ` + "`recall_memory(query, tier?, category?, limit?)`" + ` to recall relevant stored memories.

- ` + "`tier`" + ` selects which memory tier to search: ` + "`context`" + `, ` + "`long_term`" + ` (default), or ` + "`all`" + `.
- ` + "`category`" + ` optionally filters memories by category.
- ` + "`limit`" + ` defaults to 10 and is capped at 50.`
}

type Args struct {
	Query    string `json:"query" jsonschema:"Search query to match against stored memories."`
	Tier     string `json:"tier,omitempty" jsonschema:"Memory tier to search: 'context', 'long_term' (default), or 'all'."`
	Category string `json:"category,omitempty" jsonschema:"Optional category filter."`
	Limit    int    `json:"limit,omitempty" jsonschema:"Maximum number of memories to return. Defaults to 10 and is capped at 50."`
}

// Tools advertises metadata only; Handler is nil so the runtime binds it.
func (t *ToolSet) Tools(context.Context) ([]tools.Tool, error) {
	schema := tools.MustSchemaFor[Args](func(s *jsonschema.Schema) {
		if s.Properties != nil {
			if tierProp, ok := s.Properties["tier"]; ok {
				tierProp.Enum = []any{TierContext, TierLongTerm, TierAll}
			}
		}
	})

	return []tools.Tool{
		{
			Name:        ToolNameRecallMemory,
			Category:    "memory_recall",
			Description: "Recall relevant memories from long-term storage, current context, or both.",
			Parameters:  schema,
			Annotations: tools.ToolAnnotations{
				Title:        "Recall Memory",
				ReadOnlyHint: true,
			},
		},
	}, nil
}

// ClampLimit normalizes a caller-supplied limit to [1, MaxLimit], defaulting
// non-positive values to DefaultLimit.
func ClampLimit(limit int) int {
	if limit <= 0 {
		return DefaultLimit
	}
	if limit > MaxLimit {
		return MaxLimit
	}
	return limit
}
