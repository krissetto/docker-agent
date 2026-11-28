package dialog

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tui/service"
)

func TestToolConfirmationDialog_ACPSingleUseApproval(t *testing.T) {
	t.Parallel()

	state := service.NewSessionState(nil)
	ev := &runtime.ToolCallConfirmationEvent{
		SessionID: "s1",
		RequestID: "r1",
		ToolCall:  tools.ToolCall{ID: "tc1", Function: tools.FunctionCall{Name: "acp.codex.shell", Arguments: `{"cmd":"ls"}`}},
		ToolDefinition: tools.Tool{
			Name: "acp.codex.shell",
			Metadata: map[string]string{
				"acp_approval_only": "true",
				"acp_title":         "List\x07 files",
			},
		},
	}

	d := NewToolConfirmationDialog(nil, ev, state).(*toolConfirmationDialog)
	d.SetSize(100, 40)

	opts := d.options()
	require.Len(t, opts, 2)
	require.Equal(t, "No", opts[0].Label)
	require.Equal(t, "Yes, once", opts[1].Label)

	view := d.View()
	require.Contains(t, view, "List files")
	require.NotContains(t, view, "Allow all tools")
	require.NotContains(t, view, "Always allow tool")

	// Alternate keys (a, b, t, r) must be ignored and must not mutate yolo state.
	for _, r := range []rune{'a', 'b', 't', 'r'} {
		_, cmd := d.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		require.Nil(t, cmd, "key %q should be ignored", r)
		require.False(t, state.YoloMode())
	}

	// 'y' approves once.
	_, cmd := d.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	require.NotNil(t, cmd)
	require.False(t, state.YoloMode())
}

func TestToolConfirmationDialog_NativeKeepsAllChoices(t *testing.T) {
	t.Parallel()

	state := service.NewSessionState(nil)
	ev := &runtime.ToolCallConfirmationEvent{
		SessionID: "s1",
		RequestID: "r1",
		ToolCall:  tools.ToolCall{ID: "tc1", Function: tools.FunctionCall{Name: "shell"}},
		ToolDefinition: tools.Tool{
			Name: "shell",
		},
	}

	d := NewToolConfirmationDialog(nil, ev, state).(*toolConfirmationDialog)
	require.Len(t, d.options(), 6)
}
