package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// syncedExecutionState caches the last committed execution-state tables for a
// session so repeated UpdateSession / PersistCompaction calls only write deltas.
type syncedExecutionState struct {
	recallPins       []RecallPin
	turnOutcomes     map[string]string
	turnOutcomeOrder []string
	turnTimings      map[string]TurnTiming
}

func (s *SQLiteSessionStore) getSyncedState(sessionID string) *syncedExecutionState {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	if s.synced == nil {
		return nil
	}
	return s.synced[sessionID]
}

func (s *SQLiteSessionStore) setSyncedState(sessionID string, st *syncedExecutionState) {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	if s.synced == nil {
		s.synced = make(map[string]*syncedExecutionState)
	}
	s.synced[sessionID] = st
}

func (s *SQLiteSessionStore) invalidateSyncedState(sessionID string) {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	if s.synced != nil {
		delete(s.synced, sessionID)
	}
}

func (s *SQLiteSessionStore) clearSyncedState() {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	s.synced = nil
}

// loadSessionExecutionState populates RecallPins, TurnOutcomes,
// TurnOutcomeOrder, and TurnTimings from the normalized side tables. If a side
// table has no rows for the session, any legacy values already decoded from
// sessions.execution_settings remain intact.

func isMissingExecutionStateTableErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "no such table: session_")
}

func loadSessionExecutionState(ctx context.Context, q querier, sess *Session) error {
	// Recall pins
	pinRows, err := q.QueryContext(ctx, `SELECT pin_json FROM session_recall_pins WHERE session_id = ? ORDER BY position`, sess.ID)
	if err != nil {
		if isMissingExecutionStateTableErr(err) {
			return nil
		}
		return fmt.Errorf("loading session recall pins: %w", err)
	}
	var pins []RecallPin
	for pinRows.Next() {
		var raw string
		if err := pinRows.Scan(&raw); err != nil {
			pinRows.Close()
			return fmt.Errorf("scanning session recall pin: %w", err)
		}
		var pin RecallPin
		if err := json.Unmarshal([]byte(raw), &pin); err != nil {
			pinRows.Close()
			return fmt.Errorf("unmarshaling session recall pin: %w", err)
		}
		pins = append(pins, pin)
	}
	if err := pinRows.Close(); err != nil {
		return err
	}
	if err := pinRows.Err(); err != nil {
		return err
	}
	if len(pins) > 0 {
		sess.RecallPins = pins
	}

	// Turn outcomes
	outcomeRows, err := q.QueryContext(ctx, `SELECT turn_id, outcome FROM session_turn_outcomes WHERE session_id = ? ORDER BY ordinal`, sess.ID)
	if err != nil {
		return fmt.Errorf("loading session turn outcomes: %w", err)
	}
	var outcomes map[string]string
	var order []string
	for outcomeRows.Next() {
		var turnID, outcome string
		if err := outcomeRows.Scan(&turnID, &outcome); err != nil {
			outcomeRows.Close()
			return fmt.Errorf("scanning session turn outcome: %w", err)
		}
		if outcomes == nil {
			outcomes = make(map[string]string)
		}
		outcomes[turnID] = outcome
		order = append(order, turnID)
	}
	if err := outcomeRows.Close(); err != nil {
		return err
	}
	if err := outcomeRows.Err(); err != nil {
		return err
	}
	if len(outcomes) > 0 {
		sess.TurnOutcomes = outcomes
		sess.TurnOutcomeOrder = order
	}

	// Turn timings
	timingRows, err := q.QueryContext(ctx, `SELECT turn_id, timing_json FROM session_turn_timings WHERE session_id = ?`, sess.ID)
	if err != nil {
		return fmt.Errorf("loading session turn timings: %w", err)
	}
	var timings map[string]TurnTiming
	for timingRows.Next() {
		var turnID, raw string
		if err := timingRows.Scan(&turnID, &raw); err != nil {
			timingRows.Close()
			return fmt.Errorf("scanning session turn timing: %w", err)
		}
		var timing TurnTiming
		if err := json.Unmarshal([]byte(raw), &timing); err != nil {
			timingRows.Close()
			return fmt.Errorf("unmarshaling session turn timing: %w", err)
		}
		if timings == nil {
			timings = make(map[string]TurnTiming)
		}
		timings[turnID] = timing
	}
	if err := timingRows.Close(); err != nil {
		return err
	}
	if err := timingRows.Err(); err != nil {
		return err
	}
	if len(timings) > 0 {
		sess.TurnTimings = timings
	}

	return nil
}

// syncSessionExecutionStateTx incrementally persists RecallPins, TurnOutcomes,
// and TurnTimings into their normalized tables inside tx. The returned callback
// must be invoked only after tx.Commit() succeeds.
func (s *SQLiteSessionStore) syncSessionExecutionStateTx(ctx context.Context, tx *sql.Tx, sess *Session) (func(), error) {
	prev := s.getSyncedState(sess.ID)
	pins := sess.RecallPinsSnapshot()
	outcomes := sess.TurnOutcomesSnapshot()
	order := normalizeTurnOutcomeOrder(outcomes, sess.TurnOutcomeOrderSnapshot())
	timings := sess.TurnTimingsSnapshot()

	// 1. Recall pins
	if prev == nil || !slices.Equal(prev.recallPins, pins) {
		if err := replaceRecallPinsTx(ctx, tx, sess.ID, pins); err != nil {
			if isMissingExecutionStateTableErr(err) {
				return func() {}, nil
			}
			return nil, err
		}
	}

	// 2. Turn outcomes
	if err := syncTurnOutcomesTx(ctx, tx, sess.ID, prev, outcomes, order); err != nil {
		return nil, err
	}

	// 3. Turn timings
	if err := syncTurnTimingsTx(ctx, tx, sess.ID, prev, timings); err != nil {
		return nil, err
	}

	next := &syncedExecutionState{
		recallPins:       slices.Clone(pins),
		turnOutcomes:     maps.Clone(outcomes),
		turnOutcomeOrder: slices.Clone(order),
		turnTimings:      maps.Clone(timings),
	}
	return func() {
		s.setSyncedState(sess.ID, next)
	}, nil
}

// syncSessionRecallPinsTx updates only session_recall_pins inside tx.
func (s *SQLiteSessionStore) syncSessionRecallPinsTx(ctx context.Context, tx *sql.Tx, sessionID string, pins []RecallPin) (func(), error) {
	prev := s.getSyncedState(sessionID)
	if prev != nil && slices.Equal(prev.recallPins, pins) {
		return func() {}, nil
	}
	if err := replaceRecallPinsTx(ctx, tx, sessionID, pins); err != nil {
		return nil, err
	}
	cloned := slices.Clone(pins)
	return func() {
		s.syncMu.Lock()
		defer s.syncMu.Unlock()
		if s.synced != nil {
			if cur, ok := s.synced[sessionID]; ok {
				updated := *cur
				updated.recallPins = cloned
				s.synced[sessionID] = &updated
			}
		}
	}, nil
}

func replaceRecallPinsTx(ctx context.Context, tx *sql.Tx, sessionID string, pins []RecallPin) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_recall_pins WHERE session_id = ?`, sessionID); err != nil {
		return err
	}
	for i, pin := range pins {
		raw, err := json.Marshal(pin)
		if err != nil {
			return fmt.Errorf("marshaling recall pin: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO session_recall_pins (session_id, position, pin_json) VALUES (?, ?, ?)`, sessionID, i, string(raw)); err != nil {
			return err
		}
	}
	return nil
}

func normalizeTurnOutcomeOrder(outcomes map[string]string, order []string) []string {
	if len(outcomes) == 0 {
		return nil
	}
	out := make([]string, 0, len(outcomes))
	seen := make(map[string]struct{}, len(outcomes))
	for _, id := range order {
		if _, ok := outcomes[id]; ok {
			if _, dup := seen[id]; !dup {
				seen[id] = struct{}{}
				out = append(out, id)
			}
		}
	}
	if len(out) < len(outcomes) {
		var extra []string
		for id := range outcomes {
			if _, ok := seen[id]; !ok {
				extra = append(extra, id)
			}
		}
		slices.Sort(extra)
		out = append(out, extra...)
	}
	return out
}

func syncTurnOutcomesTx(ctx context.Context, tx *sql.Tx, sessionID string, prev *syncedExecutionState, outcomes map[string]string, order []string) error {
	if prev != nil && maps.Equal(prev.turnOutcomes, outcomes) && slices.Equal(prev.turnOutcomeOrder, order) {
		return nil
	}
	if len(outcomes) == 0 {
		_, err := tx.ExecContext(ctx, `DELETE FROM session_turn_outcomes WHERE session_id = ?`, sessionID)
		return err
	}
	if prev != nil {
		// Delete any removed turn IDs.
		for oldID := range prev.turnOutcomes {
			if _, ok := outcomes[oldID]; !ok {
				if _, err := tx.ExecContext(ctx, `DELETE FROM session_turn_outcomes WHERE session_id = ? AND turn_id = ?`, sessionID, oldID); err != nil {
					return err
				}
			}
		}
		// Upsert only new or changed entries.
		prevOrd := make(map[string]int, len(prev.turnOutcomeOrder))
		for i, id := range prev.turnOutcomeOrder {
			prevOrd[id] = i
		}
		for i, id := range order {
			val := outcomes[id]
			if oldVal, ok := prev.turnOutcomes[id]; ok && oldVal == val && prevOrd[id] == i {
				continue
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO session_turn_outcomes (session_id, turn_id, ordinal, outcome) VALUES (?, ?, ?, ?)
				 ON CONFLICT(session_id, turn_id) DO UPDATE SET ordinal = excluded.ordinal, outcome = excluded.outcome`,
				sessionID, id, i, val); err != nil {
				return err
			}
		}
		return nil
	}
	// No cached baseline: replace cleanly.
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_turn_outcomes WHERE session_id = ?`, sessionID); err != nil {
		return err
	}
	for i, id := range order {
		if _, err := tx.ExecContext(ctx, `INSERT INTO session_turn_outcomes (session_id, turn_id, ordinal, outcome) VALUES (?, ?, ?, ?)`, sessionID, id, i, outcomes[id]); err != nil {
			return err
		}
	}
	return nil
}

func syncTurnTimingsTx(ctx context.Context, tx *sql.Tx, sessionID string, prev *syncedExecutionState, timings map[string]TurnTiming) error {
	if prev != nil && maps.Equal(prev.turnTimings, timings) {
		return nil
	}
	if len(timings) == 0 {
		_, err := tx.ExecContext(ctx, `DELETE FROM session_turn_timings WHERE session_id = ?`, sessionID)
		return err
	}
	if prev != nil {
		for oldID := range prev.turnTimings {
			if _, ok := timings[oldID]; !ok {
				if _, err := tx.ExecContext(ctx, `DELETE FROM session_turn_timings WHERE session_id = ? AND turn_id = ?`, sessionID, oldID); err != nil {
					return err
				}
			}
		}
		for id, timing := range timings {
			if oldVal, ok := prev.turnTimings[id]; ok && oldVal == timing {
				continue
			}
			raw, err := json.Marshal(timing)
			if err != nil {
				return fmt.Errorf("marshaling turn timing: %w", err)
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO session_turn_timings (session_id, turn_id, timing_json) VALUES (?, ?, ?)
				 ON CONFLICT(session_id, turn_id) DO UPDATE SET timing_json = excluded.timing_json`,
				sessionID, id, string(raw)); err != nil {
				return err
			}
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_turn_timings WHERE session_id = ?`, sessionID); err != nil {
		return err
	}
	for id, timing := range timings {
		raw, err := json.Marshal(timing)
		if err != nil {
			return fmt.Errorf("marshaling turn timing: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO session_turn_timings (session_id, turn_id, timing_json) VALUES (?, ?, ?)`, sessionID, id, string(raw)); err != nil {
			return err
		}
	}
	return nil
}
