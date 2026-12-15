package editor

import (
	"fmt"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/history"
	"github.com/docker/docker-agent/pkg/tui/components/completion"
)

func collectEditorCmdMsgs(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if msg == nil {
		return nil
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		var out []tea.Msg
		for _, c := range batch {
			out = append(out, collectEditorCmdMsgs(c)...)
		}
		return out
	}
	return []tea.Msg{msg}
}

func hasCompletionCloseMsg(cmd tea.Cmd) bool {
	for _, msg := range collectEditorCmdMsgs(cmd) {
		if _, ok := msg.(completion.CloseMsg); ok {
			return true
		}
	}
	return false
}

func TestUpdateCompletionQuery_DoesNotBroadcastCloseWhenInactive(t *testing.T) {
	t.Parallel()

	hist, err := history.NewAtDir(t.TempDir())
	require.NoError(t, err)

	ed := New(hist)
	ed.SetSize(80, 10)
	ed.Focus()

	for _, r := range "hello world" {
		_, cmd := ed.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		require.False(t, hasCompletionCloseMsg(cmd), "unexpected completion.CloseMsg on inactive keystroke %q", string(r))
	}
}

func BenchmarkEditorTypingLargeHistory(b *testing.B) {
	hist, err := history.NewAtDir(b.TempDir())
	require.NoError(b, err)
	for i := range 5000 {
		hist.Messages = append(hist.Messages, fmt.Sprintf("previous prompt number %d with some realistic text", i))
	}

	ed := New(hist)
	ed.SetSize(100, 10)
	ed.Focus()

	keys := []tea.KeyPressMsg{
		{Code: 'z', Text: "z"},
		{Code: 'x', Text: "x"},
		{Code: 'y', Text: "y"},
		{Code: 'w', Text: "w"},
	}

	b.ResetTimer()
	for i := range b.N {
		ed.Update(keys[i%len(keys)])
		if i%64 == 63 {
			ed.SetValue("")
		}
	}
}
