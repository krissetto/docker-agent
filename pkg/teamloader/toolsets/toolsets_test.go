package toolsets

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/builtin/chathistory"
)

func TestChatHistoryCreatorRespectsCrossThread(t *testing.T) {
	t.Parallel()

	reg := NewDefaultToolsetRegistry()

	t.Run("default false advertises current only", func(t *testing.T) {
		t.Parallel()

		ts, err := reg.CreateTool(t.Context(), latest.Toolset{Type: "chat_history"}, "", nil, "")
		require.NoError(t, err)

		defs, err := ts.Tools(t.Context())
		require.NoError(t, err)
		require.Len(t, defs, 1)

		m, err := tools.SchemaToMap(defs[0].Parameters)
		require.NoError(t, err)
		props := m["properties"].(map[string]any)
		scopeProp := props["scope"].(map[string]any)
		assert.Equal(t, []any{chathistory.ScopeCurrent}, scopeProp["enum"])
	})

	t.Run("true advertises cross_thread", func(t *testing.T) {
		t.Parallel()

		ts, err := reg.CreateTool(t.Context(), latest.Toolset{Type: "chat_history", CrossThread: true}, "", nil, "")
		require.NoError(t, err)

		defs, err := ts.Tools(t.Context())
		require.NoError(t, err)
		require.Len(t, defs, 1)

		m, err := tools.SchemaToMap(defs[0].Parameters)
		require.NoError(t, err)
		props := m["properties"].(map[string]any)
		scopeProp := props["scope"].(map[string]any)
		assert.Equal(t, []any{chathistory.ScopeCurrent, chathistory.ScopeCrossThread}, scopeProp["enum"])
	})
}
