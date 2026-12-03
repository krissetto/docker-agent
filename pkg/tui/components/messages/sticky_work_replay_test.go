package messages

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app/lifecycle"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/service"
)

func TestInitialReplaySyncsWorkProjectionAfterHistoryStartMoves(t *testing.T) {
	ar := animation.NewRuntime()
	m := NewScrollableView(ar, 64, 10, &service.SessionState{}).(*model)
	t.Cleanup(func() { m.StopAnimations(); ar.Stop() })
	m.SetCompactWorkLog(true)

	sess := session.New(session.WithID("split-work-initial"))
	sess.AddMessage(session.UserMessage("investigate"))
	sess.AddMessage(session.NewAgentMessage("root", &chat.Message{
		Role:             chat.MessageRoleAssistant,
		ReasoningContent: "first reasoning",
	}))
	sess.AddMessage(session.NewAgentMessage("root", &chat.Message{
		Role:    chat.MessageRoleAssistant,
		Content: strings.Repeat("middle reply line\n\n", 8),
	}))
	sess.AddMessage(session.NewAgentMessage("root", &chat.Message{
		Role:             chat.MessageRoleAssistant,
		ReasoningContent: "second reasoning",
	}))

	BeginReplay(m, PrepareReplay(sess), nil)
	finishPreparedReplay(t, m)
	require.Greater(t, m.historyStart, 1, "historyStart should land after the first work item")

	view := ansi.Strip(m.View())
	require.Contains(t, view, "Work", "visible work suffix must render its inline Work header immediately after replay")
}

func TestStickyWorkingPinsForBoundedMidExchangeTailAndOmittedPrompt(t *testing.T) {
	midExchangeTail := func(withOmittedPrompt bool) *session.Session {
		sess := session.New(session.WithID("bounded-tail"))
		if withOmittedPrompt {
			sess.Messages = append(sess.Messages, session.Item{Error: &session.Error{Code: lifecycle.HistoryPlaceholderCode, Message: "Loading large transcript item…"}})
		}
		sess.AddMessage(session.NewAgentMessage("root", &chat.Message{
			Role:             chat.MessageRoleAssistant,
			ReasoningContent: "investigating bounded tail",
			ToolCalls:        []tools.ToolCall{{ID: "tc-1", Function: tools.FunctionCall{Name: "shell", Arguments: `{"cmd":"echo hi"}`}}},
		}))
		sess.AddMessage(session.NewAgentMessage("root", &chat.Message{
			Role:       chat.MessageRoleTool,
			ToolCallID: "tc-1",
			Content:    "hi",
		}))
		sess.AddMessage(session.NewAgentMessage("root", &chat.Message{
			Role:    chat.MessageRoleAssistant,
			Content: strings.Repeat("bounded tail answer line\n\n", 12),
		}))
		return sess
	}

	for _, tc := range []struct {
		name                      string
		start                     int
		omittedPrompt, wantSticky bool
	}{
		{"bounded mid-exchange tail", 50, false, true},
		{"omitted first item", 0, true, true},
		{"unbounded orphan", 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ar := animation.NewRuntime()
			m := NewScrollableView(ar, 64, 10, &service.SessionState{}).(*model)
			t.Cleanup(func() { m.StopAnimations(); ar.Stop() })
			m.SetCompactWorkLog(true)
			SetOlderHistoryAvailable(m, tc.start > 0)
			BeginHistoryReplay(m, PrepareReplay(midExchangeTail(tc.omittedPrompt)), nil, tc.start)
			finishPreparedReplay(t, m)
			m.SetWorkStatus(true, 0)
			finishHistoryReplay(t, m)

			frame := ansi.Strip(m.View())
			_, _, sticky := m.stickyWork()
			require.Equal(t, tc.wantSticky, sticky)
			if tc.wantSticky {
				require.Contains(t, strings.Split(frame, "\n")[0], "Working")
			}
		})
	}
}
