package runtime

import (
	"context"

	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/subagent"
)

type deferredSessionHistory struct {
	store   session.ViewHistoryStore
	total   int
	pending []QueuedMessage // used only when constructing the dormant owner
	load    chan struct{}   // one reader loads the full history when required
}

func (d *sessionDriver) historyPositionLocked() int {
	if d.history != nil {
		return d.history.total
	}
	return d.sess.ItemCount()
}

func (d *sessionDriver) readHistoryLocked(ctx context.Context, before int, storageBefore int64, limits SessionHistoryLimits, fits func(session.BoundedItemPage) bool) (session.BoundedItemPage, error) {
	if d.history != nil {
		if d.history.store != nil {
			page, err := d.history.store.ReadViewHistoryPage(ctx, d.identityID, d.history.total, before, limits.MaxItems, limits.MaxItemBytes, storageBefore, func(page session.BoundedItemPage) bool {
				d.sess.SetHistoryTurnMetadata(&page)
				return fits(page)
			})
			d.sess.SetHistoryTurnMetadata(&page)
			return page, err
		}
		if d.r != nil && d.r.sessionStore != nil {
			stored, err := readSessionOwnHistory(ctx, d.r.sessionStore, d.identityID)
			if err != nil {
				return session.BoundedItemPage{}, err
			}
			d.sess.RestoreHistoryItems(stored.Messages)
			d.history = nil
		}
	}
	return d.sess.ReadBoundedItemsWithBudget(before, limits.MaxItems, limits.MaxItemBytes, fits)
}

// evictHistoryIfPersisted unloads in-memory message history for a stopped child
// session backed by a persistent store, retaining metadata and a deferred
// history marker so subsequent views, reads, or resumes transparently reload.
func (d *sessionDriver) evictHistoryIfPersisted() {
	if d == nil || d.r == nil || d.r.sessionStore == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.sess == nil || d.history != nil || d.sess.ParentID == "" {
		return
	}
	total := d.sess.ItemCount()
	if total == 0 {
		return
	}
	viewStore, _ := d.r.sessionStore.(session.ViewHistoryStore)
	d.history = &deferredSessionHistory{
		store: viewStore,
		total: total,
	}
	d.sess.RestoreHistoryItems(nil)
}

// evictIdleChildHistoryIfPersisted unloads in-memory message history for an
// idle, settled child session backed by a persistent store, and clears its
// replay buffer if no subscribers are attached. Subsequent Submit/readChild/view
// calls transparently reload via ensureHistory.
func (d *sessionDriver) evictIdleChildHistoryIfPersisted() {
	if d == nil || d.r == nil || d.r.sessionStore == nil || (d.r.lifetime() != nil && d.r.lifetime().Err() != nil) {
		return
	}
	viewStore, ok := d.r.sessionStore.(session.ViewHistoryStore)
	if !ok {
		return
	}
	d.mu.Lock()
	if d.sess == nil || d.history != nil || d.sess.ParentID == "" || !d.sess.AsyncSubagent || d.stopped ||
		d.running() || d.starting() || d.settling() ||
		len(d.pending) != 0 || d.backgroundWorks != 0 ||
		d.completionInFlight || d.deferredCompletionReportTurnID != "" {
		d.mu.Unlock()
		return
	}
	total := d.sess.ItemCount()
	if total == 0 {
		d.mu.Unlock()
		return
	}
	d.history = &deferredSessionHistory{
		store: viewStore,
		total: total,
	}
	d.sess.RestoreHistoryItems(nil)
	sessionID := d.identityID
	d.mu.Unlock()

	if d.r.sessionEvents != nil {
		d.r.sessionEvents.ClearReplayIfNoSubscribers(sessionID)
	}
}

func (d *sessionDriver) ensureHistory(ctx context.Context) error {
	for {
		d.mu.Lock()
		history := d.history
		if history == nil {
			d.mu.Unlock()
			return nil
		}
		if load := history.load; load != nil {
			d.mu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-load:
				continue
			}
		}
		loading := make(chan struct{})
		history.load = loading
		d.mu.Unlock()

		stored, err := readSessionOwnHistory(ctx, d.r.sessionStore, d.identityID)
		if err == nil && stored.ItemCount() != history.total {
			err = &SessionError{Kind: SessionErrorConflict, SessionID: d.identityID, Operation: "load_history"}
		}
		if err == nil && hasUnhydratedSubSession(stored) {
			var treeSnap subagent.Snapshot
			if d.r != nil && d.r.subagents != nil {
				treeSnap = d.r.subagents.tree.Snapshot()
			}
			err = hydrateEmbeddedSubSessions(ctx, d.r.sessionStore, stored, treeSnap)
		}
		if err == nil {
			err = d.ownerCall(ctx, func() error {
				if d.sess == nil || d.reclaiming {
					return ErrSessionClosed
				}
				if d.history != history {
					return nil // A complete replacement won while the read was in flight.
				}
				// Preserve owner metadata and event/cursor identity. The durable
				// prefix has not changed, so outstanding page cursors remain valid.
				d.sess.RestoreHistoryItems(stored.Messages)
				d.history = nil
				return nil
			})
		}
		d.mu.Lock()
		history.load = nil
		close(loading)
		d.mu.Unlock()
		return err
	}
}

func (d *sessionDriver) viewSnapshot(ctx context.Context, metadataOnly bool) (*session.Session, error) {
	if !metadataOnly {
		return d.ownerSnapshot(ctx)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sess.MetadataSnapshot(), nil
}
