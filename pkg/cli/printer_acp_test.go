package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tools"
)

func TestPrinter_SingleUseConfirmationPrompt(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	p := NewPrinter(&buf)
	tc := tools.ToolCall{ID: "t1", Function: tools.FunctionCall{Name: "acp.codex.shell", Arguments: `{"cmd":"ls"}`}}

	res := p.PrintSingleUseConfirmation(t.Context(), "List files", tc, strings.NewReader("y\n"))
	require.Equal(t, ConfirmationReject, res) // non-TTY stdout returns reject safely
	out := buf.String()
	require.Contains(t, out, "Action requires confirmation: List files")
	require.Contains(t, out, "([y]es/[n]o)")
	require.NotContains(t, out, "[b]alanced")
	require.NotContains(t, out, "[a]ll")

	buf.Reset()
	_ = p.PrintToolCallWithConfirmation(t.Context(), tc, strings.NewReader("n\n"))
	nativeOut := buf.String()
	require.Contains(t, nativeOut, "([y]es/[b]alanced/[a]ll/[n]o)")
}
