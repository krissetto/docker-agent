package teamloader

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/memory"
)

type stubRecallStore struct {
	memory.Store

	closed bool
}

func (s *stubRecallStore) Close() error {
	s.closed = true
	return nil
}

type stubSource struct {
	name      string
	parentDir string
}

func (s stubSource) Name() string                         { return s.name }
func (s stubSource) ParentDir() string                    { return s.parentDir }
func (s stubSource) Read(context.Context) ([]byte, error) { return nil, nil }

func TestDeriveRecallNamespace(t *testing.T) {
	t.Parallel()

	// Unqualified default/empty source must fail closed ("").
	assert.Empty(t, deriveRecallNamespace(nil, "", ""))
	assert.Empty(t, deriveRecallNamespace(stubSource{name: "default"}, "", ""))

	// Qualified source produces a deterministic shared namespace (same for all agents in source).
	ns1 := deriveRecallNamespace(stubSource{name: "team.yaml", parentDir: "/workspace/a"}, "/workspace/a", "")
	ns2 := deriveRecallNamespace(stubSource{name: "team.yaml", parentDir: "/workspace/a"}, "/workspace/a", "")
	assert.NotEmpty(t, ns1)
	assert.Equal(t, ns1, ns2)

	// Different parent dir or deployment scope isolates namespace.
	nsOtherDir := deriveRecallNamespace(stubSource{name: "team.yaml", parentDir: "/workspace/b"}, "/workspace/b", "")
	assert.NotEqual(t, ns1, nsOtherDir)

	nsScoped := deriveRecallNamespace(stubSource{name: "default"}, "", "deploy-scope-1")
	assert.NotEmpty(t, nsScoped)
	assert.NotEqual(t, ns1, nsScoped)
}

func TestBuildRecallForAgent(t *testing.T) {
	t.Parallel()

	t.Run("requires recall store factory", func(t *testing.T) {
		t.Parallel()
		a := &latest.AgentConfig{
			Name:     "root",
			Toolsets: []latest.Toolset{{Type: "chat_history"}},
		}
		_, err := buildRecallForAgent(
			t.Context(), &latest.Config{}, a, stubSource{name: "team.yaml", parentDir: "/w"},
			"/w", "team", &config.RuntimeConfig{}, nil, &loadOptions{},
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "recall store factory is required")
	})

	t.Run("infers index_chat_history from chat_history toolset and honors explicit override", func(t *testing.T) {
		t.Parallel()
		var openedPath string
		store := &stubRecallStore{}
		var owned []io.Closer
		loadOpts := &loadOptions{
			ownedResources: &owned,
			recallStoreFactory: func(path string) (memory.Store, error) {
				openedPath = path
				return store, nil
			},
		}

		// Inferred true from chat_history toolset, cross_thread default false.
		a := &latest.AgentConfig{
			Name:     "root",
			Toolsets: []latest.Toolset{{Type: "chat_history"}, {Type: "memory_recall"}},
		}
		rc, err := buildRecallForAgent(
			t.Context(), &latest.Config{}, a, stubSource{name: "team.yaml", parentDir: "/w"},
			"/w", "team", &config.RuntimeConfig{}, nil, loadOpts,
		)
		require.NoError(t, err)
		require.NotNil(t, rc)
		assert.NotEmpty(t, openedPath)
		assert.True(t, rc.IndexChatHistory)
		assert.True(t, rc.ChatHistoryTool)
		assert.False(t, rc.CrossThread)
		assert.True(t, rc.MemoryRecallTool)
		assert.NotEmpty(t, rc.Namespace)
		assert.NotEmpty(t, rc.PolicyID)
		assert.Len(t, owned, 1)

		// Explicit index_chat_history: false overrides inference; cross_thread: true preserved.
		f := false
		a2 := &latest.AgentConfig{
			Name:     "root",
			Recall:   &latest.RecallConfig{IndexChatHistory: &f},
			Toolsets: []latest.Toolset{{Type: "chat_history", CrossThread: true}},
		}
		rc2, err := buildRecallForAgent(
			t.Context(), &latest.Config{}, a2, stubSource{name: "team.yaml", parentDir: "/w"},
			"/w", "team", &config.RuntimeConfig{}, nil, loadOpts,
		)
		require.NoError(t, err)
		require.NotNil(t, rc2)
		assert.False(t, rc2.IndexChatHistory)
		assert.True(t, rc2.ChatHistoryTool)
		assert.True(t, rc2.CrossThread)
		assert.False(t, rc2.MemoryRecallTool)
		assert.Equal(t, rc.Namespace, rc2.Namespace)
		assert.NotEqual(t, rc.PolicyID, rc2.PolicyID)
	})

	t.Run("policyID differs across producing agents in same namespace", func(t *testing.T) {
		t.Parallel()
		store := &stubRecallStore{}
		loadOpts := &loadOptions{
			recallStoreFactory: func(string) (memory.Store, error) { return store, nil },
		}
		tr := true
		a1 := &latest.AgentConfig{Name: "root", Recall: &latest.RecallConfig{IndexChatHistory: &tr}}
		a2 := &latest.AgentConfig{Name: "worker", Recall: &latest.RecallConfig{IndexChatHistory: &tr}}

		rc1, err := buildRecallForAgent(t.Context(), &latest.Config{}, a1, stubSource{name: "team.yaml", parentDir: "/w"}, "/w", "team", &config.RuntimeConfig{}, nil, loadOpts)
		require.NoError(t, err)
		rc2, err := buildRecallForAgent(t.Context(), &latest.Config{}, a2, stubSource{name: "team.yaml", parentDir: "/w"}, "/w", "team", &config.RuntimeConfig{}, nil, loadOpts)
		require.NoError(t, err)

		assert.Equal(t, rc1.Namespace, rc2.Namespace)
		assert.NotEqual(t, rc1.PolicyID, rc2.PolicyID)
	})
}
