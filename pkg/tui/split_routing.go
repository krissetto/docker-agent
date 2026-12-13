package tui

import (
	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/completion"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/page/chat"
)

func (m *appModel) routePaneCmd(id string, cmd tea.Cmd) tea.Cmd {
	generation, _ := m.supervisor.RouteGeneration(id)
	return paneOriginCommand(id, generation, cmd)
}

// No root state is read from the command goroutine. Generation is captured on
// the event loop and checked by handleRoutedMsg, including nested sequences.
func paneOriginCommand(id string, generation uint64, cmd tea.Cmd) tea.Cmd {
	return core.MapCommand(cmd, func(result tea.Msg) tea.Msg {
		switch result.(type) {
		case animation.TickMsg, messages.RoutedMsg, chat.GlobalMsg:
			return result
		default:
			return messages.RoutedMsg{SessionID: id, RouteGeneration: generation, Inner: result}
		}
	})
}

// Only SendMsg is origin-stamped from editor commands. Completion, blink,
// attachment loading and framework messages retain their existing routing.
func (m *appModel) stampEditorSend(cmd tea.Cmd) tea.Cmd {
	if cmd == nil || m.supervisor == nil {
		return cmd
	}
	id := m.paneFocus()
	generation, _ := m.supervisor.RouteGeneration(id)
	return stampSendCommand(id, generation, cmd)
}

func stampSendCommand(id string, generation uint64, cmd tea.Cmd) tea.Cmd {
	return core.MapCommand(cmd, func(result tea.Msg) tea.Msg {
		if msg, ok := result.(messages.SendMsg); ok {
			return messages.RoutedMsg{SessionID: id, RouteGeneration: generation, Inner: msg}
		}
		return result
	})
}

// Stamp page actions that affect the owning session, preserving unrelated command and
// framework results. Origin/generation are captured before the page Update.
func stampThinkingCycleCommand(origin string, generation uint64, cmd tea.Cmd) tea.Cmd {
	return core.MapCommand(cmd, func(result tea.Msg) tea.Msg {
		switch msg := result.(type) {
		case messages.SidebarSettingsChangedMsg:
			return messages.RoutedMsg{SessionID: origin, RouteGeneration: generation, Inner: msg}
		case messages.ResumeSessionMsg:
			msg.RouteGeneration = generation
			return messages.RoutedMsg{SessionID: origin, RouteGeneration: generation, Inner: msg}
		case messages.CycleThinkingLevelMsg:
			msg.RouteGeneration = generation
			return messages.RoutedMsg{SessionID: origin, RouteGeneration: generation, Inner: msg}
		}
		return result
	})
}

func stampAttachmentPreviewCommand(id string, generation uint64, cmd tea.Cmd) tea.Cmd {
	if id == "" || cmd == nil {
		return cmd
	}
	return core.MapCommand(cmd, func(result tea.Msg) tea.Msg {
		if _, ok := result.(messages.OpenUserAttachmentPreviewMsg); ok {
			return messages.RoutedMsg{SessionID: id, RouteGeneration: generation, Inner: result}
		}
		return result
	})
}

// The popup belongs to the focused composer. A file scan or a selection already
// in flight cannot reopen it or edit another tab after a focus transition.
type focusedCompletionMsg struct {
	owner string
	epoch uint64
	inner tea.Msg
}

func (m *appModel) scopeCompletionCommand(cmd tea.Cmd) tea.Cmd {
	if cmd == nil || m.supervisor == nil {
		return cmd
	}
	owner, epoch := m.paneFocus(), m.completionEpoch
	return core.MapCommand(cmd, func(msg tea.Msg) tea.Msg {
		switch msg.(type) {
		case completion.OpenMsg, completion.OpenedMsg, completion.CloseMsg, completion.ClosedMsg, completion.QueryMsg,
			completion.SelectedMsg, completion.SelectionChangedMsg, completion.AppendItemsMsg, completion.ReplaceItemsMsg,
			completion.SetLoadingMsg, interface{ ComposerCompletionResult() }:
			return focusedCompletionMsg{owner, epoch, msg}
		}
		return msg
	})
}
