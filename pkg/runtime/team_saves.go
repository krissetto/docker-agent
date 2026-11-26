package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/teamdef"
)

func (r *LocalRuntime) savedTeamBytes(ctx context.Context) ([]byte, error) {
	p := r.teamEdit.persistence
	if p != nil && p.Persist != nil {
		if p.ReadSaved == nil {
			return nil, errors.New("managed source cannot read its saved revision")
		}
		return p.ReadSaved(ctx)
	}
	return r.teamEdit.editor.Source().SavedBytes()
}

func (r *LocalRuntime) withTeamHistory(ctx context.Context, source string, fn func(session.TeamSaveStore, []byte) error) error {
	store, ok := r.sessionStore.(session.TeamSaveStore)
	if !ok {
		return errors.New("team history requires a file-backed session database")
	}
	return store.WithSaveLock(ctx, func() error {
		before, err := r.savedTeamBytes(ctx)
		if err != nil {
			return err
		}
		if err := store.ReconcileTeamSave(ctx, source, fmt.Sprintf("%x", sha256.Sum256(before))); err != nil {
			return err
		}
		return fn(store, before)
	})
}

func (r *LocalRuntime) teamSaveBytes(ctx context.Context, base teamdef.Revision) ([]byte, error) {
	src, err := r.teamEdit.editor.Source().SourceForLoad(base)
	if err != nil {
		return nil, err
	}
	if p := r.teamEdit.persistence; p != nil && p.SavedRepresentation != nil {
		return p.SavedRepresentation(ctx, src)
	}
	return src.Read(ctx)
}

func (r *LocalRuntime) saveTeamRevision(ctx context.Context, source, sessionID, actor string, base teamdef.Revision, restore bool) (teamEditPersistenceReceipt, error) {
	var receipt teamEditPersistenceReceipt
	err := r.withTeamHistory(ctx, source, func(store session.TeamSaveStore, before []byte) error {
		editor := r.teamEdit.editor
		data, err := r.teamSaveBytes(ctx, base)
		if err != nil {
			return err
		}
		persist := func() error {
			var err error
			receipt, err = persistTeamEditSource(ctx, editor, base, r.teamEdit.persistence)
			return err
		}
		if bytes.Equal(before, data) && !restore {
			return persist()
		}
		original, err := teamdef.TeamSaveSnapshot(before)
		if err != nil {
			return err
		}
		snapshot, err := teamdef.TeamSaveSnapshot(data)
		if err != nil {
			return err
		}
		fields, err := changedTeamFields(ctx, config.NewBytesSource("team.yaml", before), config.NewBytesSource("team.yaml", data))
		if err != nil {
			return err
		}
		id, err := store.BeginTeamSave(ctx, source, session.TeamSave{Actor: actor, SessionID: sessionID, Fields: strings.Join(fields, ", ")}, fmt.Sprintf("%x", sha256.Sum256(before)), fmt.Sprintf("%x", sha256.Sum256(data)), original, snapshot)
		if err != nil {
			return err
		}
		if err = persist(); err != nil {
			actual, readErr := r.savedTeamBytes(context.WithoutCancel(ctx))
			if readErr == nil && bytes.Equal(actual, before) {
				return errors.Join(err, store.FinishTeamSave(context.WithoutCancel(ctx), source, id, false))
			}
			return err
		}
		return store.FinishTeamSave(context.WithoutCancel(ctx), source, id, true)
	})
	return receipt, err
}
