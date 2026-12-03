package agent

import (
	"github.com/docker/docker-agent/pkg/memory"
	"github.com/docker/docker-agent/pkg/model/provider"
)

// Recall binds an agent to a trusted knowledge store and its collection policy.
// An explicit Namespace is required for sharing across sessions. Store and
// providers are borrowed for the lifetime of their owning team environment.
type Recall struct {
	Store            memory.Store
	Namespace        string
	PolicyID         string
	ExtractionModel  provider.Provider
	EmbeddingModel   provider.Provider
	IndexChatHistory bool
	ChatHistoryTool  bool
	CrossThread      bool
	MemoryRecallTool bool
}

// WithRecall captures the policy by value so later mutations by an embedder
// cannot widen a running agent's search permissions.
func WithRecall(rc *Recall) Opt {
	var frozen *Recall
	if rc != nil {
		snapshot := *rc
		frozen = &snapshot
	}
	return func(a *Agent) { a.recall = frozen }
}

func (a *Agent) Recall() *Recall {
	if a == nil || a.recall == nil {
		return nil
	}
	rc := *a.recall
	return &rc
}
