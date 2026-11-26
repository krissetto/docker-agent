package app

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/docker/docker-agent/pkg/runtime"
)

func (a *App) TeamHistory(ctx context.Context, arg string) (string, error) {
	if a == nil {
		return "", errors.New("no active session")
	}
	h := a.SessionHandle()
	reader, ok := h.(runtime.SessionTeamHistorian)
	if !ok {
		return "", errors.New("team history is unavailable in this session")
	}
	a.teamHistoryMu.Lock()
	defer a.teamHistoryMu.Unlock()
	parts := strings.Fields(arg)
	var req runtime.TeamHistoryRequest
	key := ""
	if len(parts) != 0 {
		if len(parts) != 1 {
			return "", errors.New("usage: /team-history [revision]")
		}
		key = parts[0]
		if key == "confirm" {
			if a.IsReadOnly() {
				return "", errors.New("session is read-only")
			}
			if a.teamHistoryPreview.handle != h || a.teamHistoryPreview.head == "" {
				return "", errors.New("preview a saved revision first")
			}
			key = a.teamHistoryPreview.key
			req.Expected = a.teamHistoryPreview.head
		}
		req.Original = strings.HasPrefix(key, "before-")
		var err error
		req.ID, err = strconv.ParseInt(strings.TrimPrefix(key, "before-"), 10, 64)
		if err != nil || req.ID < 1 {
			return "", errors.New("choose a revision from /team-history")
		}
	}
	a.teamHistoryPreview.head = ""
	a.teamHistoryPreview.handle = nil
	out, err := reader.TeamHistory(ctx, req)
	if err != nil {
		return "", err
	}
	if a.SessionHandle() != h {
		return "", errors.New("session changed")
	}
	if out.Restored {
		return fmt.Sprintf("Restored %s as a new save.", key), nil
	}
	if req.ID != 0 {
		a.teamHistoryPreview.handle = h
		a.teamHistoryPreview.key = key
		a.teamHistoryPreview.head = out.Head
		fields := strings.Join(out.Changes, ", ")
		if fields == "" {
			fields = "none"
		}
		return fmt.Sprintf("Restore %s · changed fields: %s\nConfirm: /team-history confirm", key, fields), nil
	}
	if len(out.Rows) == 0 {
		return "No saved team changes.", nil
	}
	var b strings.Builder
	b.WriteString("Preview: /team-history <revision>\n")
	for _, row := range out.Rows {
		fmt.Fprintf(&b, "\n%d  %s  %s  %s", row.ID, row.Created, row.Actor, row.Fields)
	}
	fmt.Fprintf(&b, "\nbefore-%d  Original saved team", out.Rows[len(out.Rows)-1].ID)
	return b.String(), nil
}
