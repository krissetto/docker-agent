package session

import (
	"context"
	"errors"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/memory"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/tools"
)

type pinExtractionModel struct{}

func (pinExtractionModel) ID() modelsdev.ID        { return modelsdev.NewID("test", "extract") }
func (pinExtractionModel) BaseConfig() base.Config { return base.Config{} }
func (pinExtractionModel) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	return nil, errors.New("unused")
}

type pinRecallStore struct{ memory.Store }

// pinRecallAgent builds an agent bound to recall. extraction=false models a
// chat-history-only (or read-only search) opt-in.
func pinRecallAgent(name string, extraction bool, namespace, policyID string) *agent.Agent {
	rc := &agent.Recall{Store: pinRecallStore{}, Namespace: namespace, PolicyID: policyID, IndexChatHistory: true, ChatHistoryTool: true, MemoryRecallTool: true}
	if extraction {
		rc.ExtractionModel = pinExtractionModel{}
	}
	return agent.New(name, "base prompt", agent.WithRecall(rc))
}
