package recallmemory

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tools"
)

func TestToolsMetadata(t *testing.T) {
	t.Parallel()

	ts, err := CreateToolSet()
	require.NoError(t, err)

	rm, ok := ts.(*ToolSet)
	require.True(t, ok)

	defs, err := ts.Tools(t.Context())
	require.NoError(t, err)
	require.Len(t, defs, 1)

	def := defs[0]
	assert.Equal(t, ToolNameRecallMemory, def.Name)
	assert.Equal(t, "memory_recall", def.Category)
	assert.True(t, def.Annotations.ReadOnlyHint)
	assert.Nil(t, def.Handler)

	m, err := tools.SchemaToMap(def.Parameters)
	require.NoError(t, err)
	props := m["properties"].(map[string]any)
	tierProp := props["tier"].(map[string]any)
	assert.Equal(t, []any{TierContext, TierLongTerm, TierAll}, tierProp["enum"])
	assert.Contains(t, props, "category")
	assert.Contains(t, props, "limit")
	assert.Contains(t, props, "query")

	instr := rm.Instructions()
	assert.Contains(t, instr, ToolNameRecallMemory)
	assert.Contains(t, instr, TierLongTerm)
}

func TestClampLimit(t *testing.T) {
	t.Parallel()

	assert.Equal(t, DefaultLimit, ClampLimit(0))
	assert.Equal(t, DefaultLimit, ClampLimit(-1))
	assert.Equal(t, 8, ClampLimit(8))
	assert.Equal(t, MaxLimit, ClampLimit(MaxLimit+10))
}
