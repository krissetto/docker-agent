package chat

import (
	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	msgtypes "github.com/docker/docker-agent/pkg/tui/messages"
)

type teamSaveResult struct {
	sequence uint64
	handle   runtime.SessionHandle
	revision string
	save     bool
	err      error
}

func (p *chatPage) teamSaveCmd(revision string) tea.Cmd {
	if p.app == nil || p.app.IsReadOnly() || p.teamSavePending {
		return nil
	}
	h := p.app.SessionHandle()
	hist, ok := h.(runtime.SessionTeamHistorian)
	if !ok {
		return nil
	}
	p.teamSaveSequence++
	seq := p.teamSaveSequence
	req := runtime.TeamHistoryRequest{Action: "status"}
	if revision != "" {
		req.Action, req.Expected = "save", revision
		p.teamSavePending = true
	}
	ctx, id := p.ctx(), p.routingID
	return func() tea.Msg {
		out, err := hist.TeamHistory(ctx, req)
		result := teamSaveResult{sequence: seq, handle: h, err: err, save: revision != ""}
		if out.Unsaved {
			result.revision = out.Head
		}
		if id != "" {
			return msgtypes.RoutedMsg{SessionID: id, Inner: result}
		}
		return result
	}
}

func (p *chatPage) finishTeamSave(msg teamSaveResult) tea.Cmd {
	if msg.sequence != p.teamSaveSequence {
		return nil
	}
	p.teamSavePending = false
	if p.app == nil || p.app.SessionHandle() != msg.handle || p.app.IsReadOnly() {
		p.sidebar.SetTeamSaveRevision("")
		return nil
	}
	if msg.save {
		if msg.err != nil {
			return tea.Batch(notification.ErrorCmd("Could not save team: "+msg.err.Error()), p.teamSaveCmd(""))
		}
		p.sidebar.SetTeamSaveRevision("")
		return tea.Batch(notification.SuccessCmd("Team changes saved"), p.teamSaveCmd(""))
	}
	p.sidebar.SetTeamSaveRevision(msg.revision)
	return nil
}
