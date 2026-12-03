package messages

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app/lifecycle"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/reasoningblock"
	"github.com/docker/docker-agent/pkg/tui/components/tool"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/types"
)

func TestReplaceHistoryItemsKeepsWorkAndReaderAnchor(t *testing.T) {
	ar := animation.NewRuntime()
	renderers := tool.NewRegistry()
	renderers.Register("check", func(_ *animation.Runtime, msg *types.Message, _ service.SessionStateReader) layout.Model {
		return &labelView{label: "tool-card: " + msg.Content[:min(24, len(msg.Content))]}
	})
	m := NewScrollableView(ar, 90, 10, &service.SessionState{}, WithToolRenderers(renderers)).(*model)
	t.Cleanup(func() { m.StopAnimations(); ar.Stop() })
	m.SetCompactWorkLog(true)
	placeholder := session.Item{Error: &session.Error{Code: lifecycle.HistoryPlaceholderCode, Message: "Loading large transcript item…"}}
	call := tools.ToolCall{ID: "check-1", Function: tools.FunctionCall{Name: "check", Arguments: `{}`}}
	prefix := session.New(session.WithID("s"))
	prefix.Messages = []session.Item{placeholder}
	prefix.AddMessage(session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleAssistant, ReasoningContent: "left thinking", ToolCalls: []tools.ToolCall{call}, ToolDefinitions: []tools.Tool{{Name: "check"}}}))
	tail := session.New(session.WithID("s"))
	tail.Messages = []session.Item{placeholder}
	tail.AddMessage(session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleAssistant, ReasoningContent: "right thinking", Content: strings.Repeat("reader anchor follows the restored tool\n\n", 36)}))
	BeginHistoryReplay(m, PrepareReplay(tail), nil, 2)
	finishPreparedReplay(t, m)
	finishHistoryReplay(t, m)
	results := make(map[string]string)
	PrependHistory(m, prefix, 0, results, nil)
	m.scrollToTop()
	require.Contains(t, ansi.Strip(m.View()), "Loading large transcript item")
	require.Equal(t, 2, m.MessageTypeCount(types.MessageTypeHistoryPlaceholder))
	require.Zero(t, m.MessageTypeCount(types.MessageTypeError))
	m.userHasScrolled = true
	m.setScrollOffset(m.slotOffset(len(m.views)-1) + 5)
	before := strings.Split(ansi.Strip(m.View()), "\n")
	beforeSticky := m.stickyWorkInset()
	toolBody := "FULL_RESULT_BEGIN " + strings.Repeat("result payload\n", 20_000) + "FULL_RESULT_END"
	result := session.New(session.WithID("s"))
	result.AddMessage(session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleTool, ToolCallID: call.ID, Content: toolBody}))
	ReplaceHistoryItem(m, 2, result, results, nil, "")
	user := session.New(session.WithID("s"))
	attachment := strings.Repeat("document contents\n", 18_000) + "FULL_ATTACHMENT_END"
	user.AddMessage(session.UserMessage("Recovered user question", chat.MessagePart{Type: chat.MessagePartTypeDocument, Document: &chat.Document{Name: "large-notes.txt", MimeType: "text/plain", Source: chat.DocumentSource{InlineText: attachment}}}))
	ReplaceHistoryItem(m, 0, user, results, nil, "")
	after := strings.Split(ansi.Strip(m.View()), "\n")
	require.Contains(t, after[0], "Work [+]")
	after = after[m.stickyWorkInset():]
	before = before[beforeSticky:]
	for i := range min(len(before), len(after)) {
		require.Equal(t, before[i][:m.contentWidth()], after[i][:m.contentWidth()], "reader body row %d", i)
	}
	require.Equal(t, 1, m.MessageTypeCount(types.MessageTypeAssistantReasoningBlock))
	require.Zero(t, m.MessageTypeCount(types.MessageTypeHistoryPlaceholder))
	require.Equal(t, attachment, m.messages[0].Attachments[0].Text)
	block := m.views[1].(*reasoningblock.Model)
	require.Equal(t, "left thinking\n\nright thinking", block.Reasoning())
	block.ToolCards(func(msg *types.Message, _ layout.Model) { require.Equal(t, toolBody, msg.Content) })
	m.SetCompactWorkLog(false)
	m.SetSize(90, 22)
	m.scrollToTop()
	block.Toggle()
	m.invalidateItem(1)
	frame := ansi.Strip(m.View())
	for _, text := range []string{"Recovered user question", "large-notes.txt", "tool-card: FULL_RESULT_BEGIN"} {
		require.Contains(t, frame, text)
	}
}

func numberedLines(label string, n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "%s %02d\n\n", label, i)
	}
	return b.String()
}

func newHistoryItemTestModel(t *testing.T, sess *session.Session) *model {
	t.Helper()
	ar := animation.NewRuntime()
	m := NewScrollableView(ar, 80, 10, &service.SessionState{}).(*model)
	t.Cleanup(func() { m.StopAnimations(); ar.Stop() })
	m.SetCompactWorkLog(true)
	BeginHistoryReplay(m, PrepareReplay(sess), nil, 0)
	finishPreparedReplay(t, m)
	finishHistoryReplay(t, m)
	return m
}

func TestReplaceHistoryItemKeepsBottomPinWithoutBounceOrSlack(t *testing.T) {
	placeholder := session.Item{Error: &session.Error{Code: lifecycle.HistoryPlaceholderCode, Message: "Loading large transcript item…"}}
	call := tools.ToolCall{ID: "tc-pin", Function: tools.FunctionCall{Name: "shell", Arguments: `{}`}}
	for _, tc := range []struct {
		name string
		grow bool
	}{
		{"shrink_tool_result", false},
		{"grow_large_user", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := session.New(session.WithID("pin"))
			sess.AddMessage(session.UserMessage("first prompt"))
			sess.AddMessage(session.NewAgentMessage("root", &chat.Message{
				Role:             chat.MessageRoleAssistant,
				ReasoningContent: "thinking",
				ToolCalls:        []tools.ToolCall{call},
			}))
			sess.Messages = append(sess.Messages, placeholder) // position 2
			sess.AddMessage(session.NewAgentMessage("root", &chat.Message{
				Role:    chat.MessageRoleAssistant,
				Content: numberedLines("pinned tail line", 20),
			}))

			m := newHistoryItemTestModel(t, sess)
			beforeRows := strings.Split(ansi.Strip(m.View()), "\n")
			require.False(t, m.userHasScrolled)
			require.True(t, m.isAtBottom())
			require.Zero(t, m.bottomSlack)

			replacement := session.New(session.WithID("pin"))
			if tc.grow {
				replacement.AddMessage(session.UserMessage(numberedLines("expanded large item", 20)))
			} else {
				replacement.AddMessage(session.NewAgentMessage("root", &chat.Message{
					Role:       chat.MessageRoleTool,
					ToolCallID: call.ID,
					Content:    "completed tool output",
				}))
			}
			ReplaceHistoryItem(m, 2, replacement, make(map[string]string), nil, "")

			afterRows := strings.Split(ansi.Strip(m.View()), "\n")
			require.False(t, m.userHasScrolled, "pinned reader must stay pinned")
			require.Zero(t, m.bottomSlack, "replacing an offscreen placeholder must not introduce bottom slack")
			require.True(t, m.isAtBottom(), "pinned reader must remain at bottom")
			require.Equal(t, beforeRows[len(beforeRows)-1], afterRows[len(afterRows)-1], "bottom row must not bounce")
		})
	}
}

func TestReplaceHistoryItemKeepsReaderAnchorWithUnmaterializedAbove(t *testing.T) {
	placeholder := session.Item{Error: &session.Error{Code: lifecycle.HistoryPlaceholderCode, Message: "Loading large transcript item…"}}
	call := tools.ToolCall{ID: "tc-anchor", Function: tools.FunctionCall{Name: "shell", Arguments: `{}`}}
	sess := session.New(session.WithID("anchor"))
	sess.AddMessage(session.UserMessage("prompt 0"))
	sess.AddMessage(session.NewAgentMessage("root", &chat.Message{
		Role:    chat.MessageRoleAssistant,
		Content: numberedLines("above block line", 8),
	}))
	sess.AddMessage(session.NewAgentMessage("root", &chat.Message{
		Role:             chat.MessageRoleAssistant,
		ReasoningContent: "thinking",
		ToolCalls:        []tools.ToolCall{call},
	}))
	sess.Messages = append(sess.Messages, placeholder) // position 3
	sess.AddMessage(session.NewAgentMessage("root", &chat.Message{
		Role:    chat.MessageRoleAssistant,
		Content: numberedLines("anchored reply line", 18),
	}))

	m := newHistoryItemTestModel(t, sess)
	phIdx := -1
	for i, msg := range m.messages {
		if msg.Type == types.MessageTypeHistoryPlaceholder {
			phIdx = i
			break
		}
	}
	require.GreaterOrEqual(t, phIdx, 0)
	m.userHasScrolled = true
	m.setScrollOffset(m.slotOffset(phIdx))
	before := strings.Split(ansi.Strip(m.View()), "\n")[m.stickyWorkInset():]
	anchorRow := -1
	for y, row := range before {
		if strings.Contains(row, "anchored reply line 00") {
			anchorRow = y
			break
		}
	}
	require.Positive(t, anchorRow, "expected numbered reply row below placeholder")

	replacement := session.New(session.WithID("anchor"))
	replacement.AddMessage(session.NewAgentMessage("root", &chat.Message{
		Role:       chat.MessageRoleTool,
		ToolCallID: call.ID,
		Content:    "tool result body",
	}))
	ReplaceHistoryItem(m, 3, replacement, make(map[string]string), nil, "")

	after := strings.Split(ansi.Strip(m.View()), "\n")[m.stickyWorkInset():]
	require.Equal(t, before[anchorRow], after[anchorRow], "exact numbered reply row must stay at the same body row")
}

func TestReplaceHistoryItemKeepsStickyWorkAndSelection(t *testing.T) {
	placeholder := session.Item{Error: &session.Error{Code: lifecycle.HistoryPlaceholderCode, Message: "Loading large transcript item…"}}
	sess := session.New(session.WithID("sticky-sel"))
	sess.Messages = append(sess.Messages, placeholder) // position 0: deferred user prompt
	sess.AddMessage(session.NewAgentMessage("root", &chat.Message{
		Role:             chat.MessageRoleAssistant,
		ReasoningContent: "investigating",
	}))
	sess.AddMessage(session.NewAgentMessage("root", &chat.Message{
		Role:    chat.MessageRoleAssistant,
		Content: numberedLines("selectable answer text", 18),
	}))

	m := newHistoryItemTestModel(t, sess)
	m.scrollToTop()
	m.userHasScrolled = true
	m.setScrollOffset(m.slotOffset(len(m.views)-1) + 4)
	rows := strings.Split(ansi.Strip(m.View()), "\n")
	require.Contains(t, rows[0], "Work [+]")

	// Select "selectable" on a visible reply row (per be17eea70, sticky Work stays pinned).
	selected := false
	for y := 2; y < len(rows)-1; y++ {
		start := strings.Index(rows[y], "selectable")
		if start < 0 {
			continue
		}
		x := m.xPos + ansi.StringWidth(rows[y][:start])
		screenY := y + m.yPos
		m.handleMouseClick(tea.MouseClickMsg{Button: tea.MouseLeft, X: x, Y: screenY})
		m.handleMouseMotion(tea.MouseMotionMsg{X: x + len("selectable"), Y: screenY})
		m.handleMouseRelease(tea.MouseReleaseMsg{Button: tea.MouseLeft, X: x + len("selectable"), Y: screenY})
		require.Equal(t, "selectable", m.extractSelectedText())
		selected = true
		break
	}
	require.True(t, selected, "no selectable reply row in fixture")
	copyID := m.selection.pendingCopyID

	// Hydrate the offscreen user prompt placeholder at position 0.
	user := session.New(session.WithID("sticky-sel"))
	user.AddMessage(session.UserMessage(numberedLines("recovered prompt line", 10)))
	ReplaceHistoryItem(m, 0, user, make(map[string]string), nil, "")

	afterRows := strings.Split(ansi.Strip(m.View()), "\n")
	require.Contains(t, afterRows[0], "Work [+]", "sticky Work must stay pinned after offscreen hydration")
	require.Equal(t, "selectable", m.extractSelectedText(), "offscreen hydration must not clear or shift active selection")
	require.Equal(t, copyID, m.selection.pendingCopyID, "live selection gesture state must be preserved")
}
