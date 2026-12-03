// Package chathistory provides a metadata-only read-only toolset for searching
// chat history. The runtime owns the execution handler so it can enforce
// thread/session scoping and authentication boundaries.
package chathistory

import (
	"context"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/docker/docker-agent/pkg/tools"
)

const (
	ToolNameSearchChatHistory = "search_chat_history"

	ScopeCurrent     = "current"
	ScopeCrossThread = "cross_thread"

	DefaultLimit = 10
	MaxLimit     = 50
)

// ToolSet advertises the search_chat_history tool metadata and instructions.
type ToolSet struct {
	crossThread bool
}

var (
	_ tools.ToolSet      = (*ToolSet)(nil)
	_ tools.Instructable = (*ToolSet)(nil)
)

// CreateToolSet builds the default chat_history toolset with cross-thread
// search disabled so unauthenticated callers are never exposed to it by default.
func CreateToolSet() (tools.ToolSet, error) {
	return New(false), nil
}

// New builds a chat_history toolset. Set crossThread to true only when the
// caller is authorized to search across threads.
func New(crossThread bool) *ToolSet {
	return &ToolSet{crossThread: crossThread}
}

// CrossThreadEnabled reports whether cross-thread search is enabled.
func (t *ToolSet) CrossThreadEnabled() bool {
	return t.crossThread
}

// Instructions returns static usage guidance for the agent.
func (t *ToolSet) Instructions() string {
	if t.crossThread {
		return `## Chat History Search

Use ` + "`search_chat_history(query, scope?, limit?)`" + ` to search past messages in chat history.

- ` + "`scope`" + ` defaults to ` + "`current`" + ` (the current thread/session) and may be set to ` + "`cross_thread`" + ` to search across previous threads.
- ` + "`limit`" + ` defaults to 10 and is capped at 50.`
	}

	return `## Chat History Search

Use ` + "`search_chat_history(query, scope?, limit?)`" + ` to search earlier messages in the current thread/session.

- ` + "`scope`" + ` is restricted to ` + "`current`" + ` (default).
- ` + "`limit`" + ` defaults to 10 and is capped at 50.`
}

type SearchChatHistoryArgs struct {
	Query string `json:"query" jsonschema:"Search query to match against chat history."`
	Scope string `json:"scope,omitempty" jsonschema:"Search scope. Defaults to 'current'."`
	Limit int    `json:"limit,omitempty" jsonschema:"Maximum number of results to return. Defaults to 10 and is capped at 50."`
}

// Tools advertises metadata only; Handler is nil so the runtime binds it.
func (t *ToolSet) Tools(context.Context) ([]tools.Tool, error) {
	allowedScopes := []any{ScopeCurrent}
	desc := "Search earlier messages in the current chat thread/session."
	if t.crossThread {
		allowedScopes = []any{ScopeCurrent, ScopeCrossThread}
		desc = "Search messages in chat history (current thread by default, or cross_thread)."
	}

	schema := tools.MustSchemaFor[SearchChatHistoryArgs](func(s *jsonschema.Schema) {
		if s.Properties != nil {
			if scopeProp, ok := s.Properties["scope"]; ok {
				scopeProp.Enum = allowedScopes
			}
		}
	})

	return []tools.Tool{
		{
			Name:        ToolNameSearchChatHistory,
			Category:    "chat_history",
			Description: desc,
			Parameters:  schema,
			Annotations: tools.ToolAnnotations{
				Title:        "Search Chat History",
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
