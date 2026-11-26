package session

import (
	"context"
	"database/sql"
	"errors"

	"github.com/docker/docker-agent/pkg/memory/database"
)

type TeamSave struct {
	ID                                int64
	Actor, SessionID, Created, Fields string
}
type TeamSaveStore interface {
	WithSaveLock(ctx context.Context, fn func() error) error
	ReconcileTeamSave(ctx context.Context, source, actual string) error
	BeginTeamSave(ctx context.Context, source string, row TeamSave, before, after string, original, snapshot []byte) (int64, error)
	FinishTeamSave(ctx context.Context, source string, id int64, committed bool) error
	TeamSaves(ctx context.Context, source string) ([]TeamSave, error)
	TeamSaveSnapshot(ctx context.Context, source string, id int64, original bool) ([]byte, error)
}

func (s *SQLiteSessionStore) WithSaveLock(ctx context.Context, fn func() error) error {
	var path string
	if err := s.db.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&path); err != nil {
		return err
	}
	if path == "" {
		return errors.New("team saves require a file-backed session database")
	}
	lock := database.NewFileLock(path + ".team-save.lock")
	if err := lock.Lock(ctx); err != nil {
		return err
	}
	return errors.Join(fn(), lock.Unlock())
}

func (s *SQLiteSessionStore) ReconcileTeamSave(ctx context.Context, source, actual string) error {
	var id int64
	var before, after string
	err := s.db.QueryRowContext(ctx, `SELECT id,before_hash,after_hash FROM saved_teams WHERE source=? AND committed=0`, source).Scan(&id, &before, &after)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if actual != after && actual != before {
		return errors.New("interrupted team save conflicts with external changes")
	}
	return s.FinishTeamSave(ctx, source, id, actual == after)
}

func (s *SQLiteSessionStore) BeginTeamSave(ctx context.Context, source string, row TeamSave, before, after string, original, snapshot []byte) (int64, error) {
	r, err := s.db.ExecContext(ctx, `INSERT INTO saved_teams(source,actor,session_id,before_hash,after_hash,original,snapshot,fields) VALUES(?,?,?,?,?,?,?,?)`, source, row.Actor, row.SessionID, before, after, original, snapshot, row.Fields)
	if err != nil {
		return 0, err
	}
	return r.LastInsertId()
}

func (s *SQLiteSessionStore) FinishTeamSave(ctx context.Context, source string, id int64, committed bool) error {
	q := `DELETE FROM saved_teams WHERE source=? AND id=? AND committed=0`
	if committed {
		q = `UPDATE saved_teams SET committed=1 WHERE source=? AND id=? AND committed=0`
	}
	_, err := s.db.ExecContext(ctx, q, source, id)
	return err
}

func (s *SQLiteSessionStore) TeamSaves(ctx context.Context, source string) ([]TeamSave, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,actor,session_id,created,fields FROM saved_teams WHERE source=? AND committed=1 ORDER BY id DESC`, source)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TeamSave
	for rows.Next() {
		var r TeamSave
		if err := rows.Scan(&r.ID, &r.Actor, &r.SessionID, &r.Created, &r.Fields); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *SQLiteSessionStore) TeamSaveSnapshot(ctx context.Context, source string, id int64, original bool) ([]byte, error) {
	var out []byte
	err := s.db.QueryRowContext(ctx, `SELECT CASE WHEN ? THEN original ELSE snapshot END FROM saved_teams WHERE source=? AND id=? AND committed=1`, original, source, id).Scan(&out)
	return out, err
}
