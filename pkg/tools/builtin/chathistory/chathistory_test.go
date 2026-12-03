package chathistory

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tools"
)

func TestToolsMetadata_CurrentOnlyDefault(t *testing.T) {
	t.Parallel()

	ts, err := CreateToolSet()
	require.NoError(t, err)

	ct, ok := ts.(*ToolSet)
	require.True(t, ok)
	assert.False(t, ct.CrossThreadEnabled())

	defs, err := ts.Tools(t.Context())
	require.NoError(t, err)
	require.Len(t, defs, 1)

	def := defs[0]
	assert.Equal(t, ToolNameSearchChatHistory, def.Name)
	assert.Equal(t, "chat_history", def.Category)
	assert.True(t, def.Annotations.ReadOnlyHint)
	assert.Nil(t, def.Handler)

	m, err := tools.SchemaToMap(def.Parameters)
	require.NoError(t, err)
	props := m["properties"].(map[string]any)
	scopeProp := props["scope"].(map[string]any)
	assert.Equal(t, []any{ScopeCurrent}, scopeProp["enum"])

	instr := ct.Instructions()
	assert.Contains(t, instr, ToolNameSearchChatHistory)
	assert.NotContains(t, instr, ScopeCrossThread)
}

func TestToolsMetadata_CrossThreadEnabled(t *testing.T) {
	t.Parallel()

	ts := New(true)
	assert.True(t, ts.CrossThreadEnabled())

	defs, err := ts.Tools(t.Context())
	require.NoError(t, err)
	require.Len(t, defs, 1)

	m, err := tools.SchemaToMap(defs[0].Parameters)
	require.NoError(t, err)
	props := m["properties"].(map[string]any)
	scopeProp := props["scope"].(map[string]any)
	assert.Equal(t, []any{ScopeCurrent, ScopeCrossThread}, scopeProp["enum"])

	instr := ts.Instructions()
	assert.Contains(t, instr, ToolNameSearchChatHistory)
	assert.Contains(t, instr, ScopeCrossThread)
}

func TestClampLimit(t *testing.T) {
	t.Parallel()

	assert.Equal(t, DefaultLimit, ClampLimit(0))
	assert.Equal(t, DefaultLimit, ClampLimit(-3))
	assert.Equal(t, 12, ClampLimit(12))
	assert.Equal(t, MaxLimit, ClampLimit(MaxLimit+1))
}
