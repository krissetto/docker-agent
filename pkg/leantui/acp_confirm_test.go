package leantui

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/leantui/ui"
	"github.com/docker/docker-agent/pkg/tools"
	tuitypes "github.com/docker/docker-agent/pkg/tui/types"
)

func TestLeanTUIConfirmModel_SingleUseRendering(t *testing.T) {
	t.Parallel()

	tc := tools.ToolCall{ID: "t1", Function: tools.FunctionCall{Name: "acp.codex.shell"}}
	def := tools.Tool{Name: "acp.codex.shell"}

	single := &ui.ConfirmModel{
		Tool:      def.Name,
		Title:     "Run tests",
		SingleUse: true,
		View:      *ui.NewToolView("agent", tc, def, tuitypes.ToolStatusConfirmation),
	}
	out := strings.Join(single.Render(120), "\n")
	require.Contains(t, out, "Approve action: Run tests")
	require.Contains(t, out, "[y] yes, once   [n] no")
	require.NotContains(t, out, "always this tool")
	require.NotContains(t, out, "whole session")

	native := &ui.ConfirmModel{
		Tool: def.Name,
		View: *ui.NewToolView("agent", tc, def, tuitypes.ToolStatusConfirmation),
	}
	nativeOut := strings.Join(native.Render(120), "\n")
	require.Contains(t, nativeOut, "Approve tool call")
	require.Contains(t, nativeOut, "[a] always this tool")
	require.Contains(t, nativeOut, "[s] whole session")
}
