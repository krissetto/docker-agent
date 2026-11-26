package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/teamdef"
	"github.com/docker/docker-agent/pkg/tools/builtin/teamedit"
)

type TeamHistoryRequest struct {
	Action   string `json:"action,omitempty"`
	ID       int64
	Original bool
	Expected string
}
type TeamHistoryResult struct {
	SessionID, Source, Head string
	Rows                    []session.TeamSave
	Changes                 []string
	Restored                bool
	Unsaved                 bool `json:"unsaved,omitempty"`
}
type SessionTeamHistorian interface {
	TeamHistory(ctx context.Context, req TeamHistoryRequest) (TeamHistoryResult, error)
}

func (s *remoteSession) TeamHistory(ctx context.Context, req TeamHistoryRequest) (TeamHistoryResult, error) {
	var out TeamHistoryResult
	err := s.runtime.client.sessionJSON(ctx, http.MethodPost, s.endpoint("team-history"), req, &out)
	if err == nil && (out.SessionID != s.ID() || s.runtime.source != "" && out.Source != s.runtime.source) {
		err = protocolError(errors.New("wrong session team history"))
	}
	return out, err
}

func (h *sessionHandle) TeamHistory(ctx context.Context, req TeamHistoryRequest) (TeamHistoryResult, error) {
	var out TeamHistoryResult
	r := h.runtime
	if r.teamEdit == nil || r.teamEnvironments == nil {
		return out, errors.New("team editing is unavailable")
	}
	switch req.Action {
	case "status", "save":
		if req.ID != 0 || req.Original || (req.Action == "save") != (req.Expected != "") {
			return out, errors.New("invalid team save request")
		}
	case "":
		if req.ID < 0 || req.ID == 0 && (req.Expected != "" || req.Original) {
			return out, errors.New("invalid revision")
		}
	default:
		return out, errors.New("invalid revision")
	}
	d := h.driver
	binding := d.activeBinding()
	sess := d.session()
	lease, err := r.teamEnvironments.AcquireCurrent()
	if err != nil {
		return out, err
	}
	defer func() { _ = lease.Release(context.WithoutCancel(ctx)) }()
	env := lease.Environment()
	if sess == nil {
		return out, ErrSessionStopped
	}
	if source, _ := sess.Attribute("docker-agent.actor.source"); source != "" && source != env.SourceID() {
		return out, errors.New("source has changed")
	}
	actor, err := teamEditActorFromSession(env, sess)
	if err != nil {
		return out, err
	}
	a, err := env.Team().Agent(binding.agentName)
	if err != nil {
		return out, err
	}
	opCtx := context.WithValue(ctx, teamEnvironmentContextKey{}, env)
	defs := filterExcludedTools(r.teamEditDefinitions(opCtx, sess, a), sess.ExcludedTools)
	canEdit, canSave := false, false
	for _, t := range defs {
		canEdit = canEdit || t.Name == teamedit.ToolName
		canSave = canSave || t.Name == teamedit.PersistToolName
	}
	if !canEdit || !canSave {
		return out, errors.New("team history requires team edit and persist permission")
	}
	base := r.teamEdit.editor.CurrentRevision()
	if base.ID != env.RevisionID() || req.Expected != "" && base.ID != req.Expected {
		return out, errors.New("team changed; preview again")
	}
	out.SessionID, out.Source, out.Head = h.ID(), env.SourceID(), base.ID
	if req.Action == "status" {
		if _, ok := r.sessionStore.(session.TeamSaveStore); !ok {
			return out, nil
		}
		if base.Generation > 1 {
			before, err := r.savedTeamBytes(ctx)
			if err != nil {
				return out, err
			}
			working, err := r.teamSaveBytes(ctx, base)
			if err != nil {
				return out, err
			}
			out.Unsaved = !bytes.Equal(before, working)
		}
		return out, d.validateBinding(ctx, binding)
	}
	if req.Action == "save" {
		if err := d.validateBinding(ctx, binding); err != nil {
			return out, err
		}
		_, err := r.saveTeamRevision(ctx, out.Source, h.ID(), actor.AgentKey, base, false)
		return out, err
	}
	var snapshot []byte
	err = r.withTeamHistory(ctx, out.Source, func(store session.TeamSaveStore, _ []byte) error {
		var err error
		if req.ID == 0 {
			out.Rows, err = store.TeamSaves(ctx, out.Source)
		} else {
			snapshot, err = store.TeamSaveSnapshot(ctx, out.Source, req.ID, req.Original)
		}
		return err
	})
	if err != nil {
		return out, err
	}
	if req.ID == 0 {
		if r.teamEdit.grant.Mode != "full" {
			view, err := r.teamEdit.editor.Inspect(ctx, base, actor)
			if err != nil {
				return out, err
			}
			for i, row := range out.Rows {
				var fields []string
				for field := range strings.SplitSeq(row.Fields, ", ") {
					if slices.ContainsFunc(view.Agents, func(a teamdef.AgentView) bool { return strings.HasPrefix(field, "agents."+a.Key+".") }) {
						fields = append(fields, field)
					}
				}
				out.Rows[i].Fields = strings.Join(fields, ", ")
			}
		}
		return out, d.validateBinding(ctx, binding)
	}
	src, err := r.teamEdit.editor.Source().SourceForLoad(base)
	if err != nil {
		return out, err
	}
	data, err := src.Read(ctx)
	if err != nil {
		return out, err
	}
	_, out.Changes, err = r.teamEdit.editor.RestoreCandidate(base, actor, data, snapshot)
	if err != nil {
		return out, err
	}
	if req.Expected == "" {
		return out, d.validateBinding(ctx, binding)
	}
	if err := d.ownerCall(ctx, func() error {
		if err := d.validateBindingLocked(binding); err != nil {
			return err
		}
		if err := d.admitLocked(SessionOperationSwitchAgent); err != nil {
			return err
		}
		if d.viewDormant {
			return errors.New("active session must be idle to restore")
		}
		d.switchReserved = true
		return nil
	}); err != nil {
		return out, err
	}
	defer func() {
		_ = d.ownerCall(context.WithoutCancel(ctx), func() error { d.switchReserved = false; return nil })
	}()
	identity := executionIdentity{environment: lease}
	res, err := r.teamEdit.editor.RestoreCoordinated(ctx, base, actor, snapshot, func(receipt teamdef.EditResult, candidate config.Source, commit func() error) error {
		return r.buildAndPublishEditedEnvironment(ctx, identity, receipt, candidate, commit)
	})
	if err != nil {
		return out, err
	}
	if _, err = r.saveTeamRevision(ctx, out.Source, h.ID(), actor.AgentKey, res.Revision, true); err != nil {
		return out, fmt.Errorf("restored working copy, but save did not complete: %w", err)
	}
	out.Restored = true
	out.Head = res.Revision.ID
	return out, nil
}
