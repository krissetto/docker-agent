package runtime

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tools"
)

func TestToolCallConfirmationEvent_SingleUseApprovalAndTitle(t *testing.T) {
	t.Parallel()

	// Hook-enriched Metadata must NOT be trusted for SingleUseApproval.
	hookOnly := &ToolCallConfirmationEvent{
		ToolCall: tools.ToolCall{Function: tools.FunctionCall{Name: "shell"}},
		Metadata: map[string]string{"acp_approval_only": "true"},
	}
	require.False(t, hookOnly.SingleUseApproval())

	// Immutable ToolDefinition.Metadata["acp_approval_only"] == "true" enables single-use mode.
	acpEv := &ToolCallConfirmationEvent{
		ToolCall: tools.ToolCall{Function: tools.FunctionCall{Name: "acp.codex.shell"}},
		ToolDefinition: tools.Tool{
			Name:        "acp.codex.shell",
			Description: "fallback",
			Metadata: map[string]string{
				"acp_approval_only": "true",
				"acp_title":         "Run\x07 \x1b[31mtests\nnow",
			},
		},
	}
	require.True(t, acpEv.SingleUseApproval())
	require.Equal(t, "Run [31mtests now", acpEv.ApprovalTitle())

	// All-control title falls back to function name.
	ctrlOnly := &ToolCallConfirmationEvent{
		ToolCall: tools.ToolCall{Function: tools.FunctionCall{Name: "acp.codex.edit"}},
		ToolDefinition: tools.Tool{
			Metadata: map[string]string{
				"acp_approval_only": "true",
				"acp_title":         "\x00\x07\n\t",
			},
		},
	}
	require.Equal(t, "acp.codex.edit", ctrlOnly.ApprovalTitle())
}
