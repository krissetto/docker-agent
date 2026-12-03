package runtime

import (
	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/memory"
)

// newRecallAgent binds recall-pin tests to the agent recall configuration.
// extraction=false models a chat-history-only opt-in. Binding rebinds are
// covered by the session-package pin tests.
func newRecallAgent(name string, store memory.Store, extraction bool, opts ...agent.Opt) *agent.Agent {
	rc := &agent.Recall{Store: store, Namespace: "ns", PolicyID: "policy", IndexChatHistory: true, ChatHistoryTool: true}
	if extraction {
		rc.ExtractionModel = &warmupProvider{}
	}
	return agent.New(name, "static instructions", append(opts, agent.WithRecall(rc))...)
}
