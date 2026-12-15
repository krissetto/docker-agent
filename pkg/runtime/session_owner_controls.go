package runtime

import (
	"context"
	"sync/atomic"

	"github.com/docker/docker-agent/pkg/subagent"
)

type driverStopRequest struct {
	done            chan struct{}
	deleting        atomic.Bool
	applied         atomic.Bool
	withdraw        atomic.Bool
	explicitStopped atomic.Bool
	// retiring marks an internal stop issued while the driver is being removed.
	retiring atomic.Bool
}

// Control requests have bounded, coalescing mailboxes independent of ordinary
// owner admission. Cancellation takes effect even while the owner is occupied.
func (d *sessionDriver) requestStop(deleting bool) bool {
	return d.requestStopWithIntent(deleting, false)
}

func (d *sessionDriver) requestStopWithIntent(deleting, withdraw bool) bool {
	return d.requestStopIntent(deleting, withdraw, false, false)
}

func (d *sessionDriver) requestStopWithExplicitStopped() bool {
	return d.requestStopIntent(false, false, true, false)
}

func (d *sessionDriver) requestStopIntent(deleting, withdraw, explicitStopped, retiring bool) bool {
	var request *driverStopRequest
	for {
		previous := d.stopRequest.Load()
		if previous != nil && !previous.applied.Load() {
			request = previous
			if deleting {
				request.deleting.Store(true)
			}
			if withdraw {
				request.withdraw.Store(true)
			}
			if explicitStopped {
				request.explicitStopped.Store(true)
			}
			if retiring {
				request.retiring.Store(true)
			}
			if d.stopRequest.Load() == request && !request.applied.Load() {
				break
			}
			continue
		}
		next := &driverStopRequest{done: make(chan struct{})}
		next.deleting.Store(deleting)
		next.withdraw.Store(withdraw)
		next.explicitStopped.Store(explicitStopped)
		next.retiring.Store(retiring)
		if d.stopRequest.CompareAndSwap(previous, next) {
			request = next
			break
		}
	}
	state := d.registrySnapshot()
	state.cancelExecution()
	select {
	case d.stopWake <- struct{}{}:
	default:
	}
	return state.cancel != nil || state.compactCancel != nil
}

func (d *sessionDriver) awaitStop(ctx context.Context) error {
	request := d.stopRequest.Load()
	if request == nil {
		return nil
	}
	select {
	case <-request.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-d.ownerDone:
		return d.retiredOwnerError()
	}
}

func (d *sessionDriver) applyStopLocked() {
	request := d.stopRequest.Load()
	if request == nil {
		return
	}
	if request.applied.Load() {
		return
	}
	// Seal the joinable receipt before consuming its atomic intents. A late
	// joiner retries with a fresh request and wake rather than racing cleanup.
	request.applied.Store(true)
	if request.deleting.Load() {
		d.events.FenceDelete(d.sessionIDLocked())
	}
	// Dormancy is observable only for stops that leave the view alive; deletion
	// and internal retirement end it without a transient dormancy notification.
	suppressDormancy := request.deleting.Load() || request.retiring.Load()
	(driverRegistryState{cancel: d.cancel, compactCancel: d.compactCancel, skillCancel: d.skillCancel}).cancelExecution()
	if d.pauseCh != nil {
		close(d.pauseCh)
		d.pauseCh = nil
	}
	if !request.deleting.Load() {
		d.flushAllDeferredAcceptedLocked()
	}
	d.deferredAccepted = nil
	d.deferredAcceptedOrder = nil
	d.causalReportOnly = false
	d.causalReports = nil
	d.causalReportOrder = nil
	d.deferredCompletionReportTurnID = ""
	d.pending = nil
	d.stopped = true
	if request.withdraw.Swap(false) {
		d.durableStopRequested = true
		d.explicitStopped = true
	}
	if request.explicitStopped.Swap(false) {
		d.explicitStopped = true
	}
	if !suppressDormancy {
		d.events.Publish(d.sessionIDLocked(), &DormancyChangedEvent{AgentContext: newAgentContext(d.AgentNameLocked()), Type: "session_dormancy_changed", SessionID: d.sessionIDLocked(), Dormant: d.viewDormant, Stopped: d.explicitStopLocked()})
	}
	d.invalidateTitleLocked()
	d.stoppedView = false
	d.resolveInteractionsLocked()
	d.notifyTurnChangedLocked()
	d.skillGeneration++
	d.skillOperationID = ""
	d.skillCancel = nil
	d.signalStartDoneLocked()
	close(request.done)
}

// Capture/enqueue is serialized by the manager; each owner consumes only its
// newest subtree, retaining root and nested-session journal ordering.
func (d *sessionDriver) enqueueTreeProjection(tree subagent.Snapshot) {
	d.treeProjection.Store(&tree)
	select {
	case d.treeWake <- struct{}{}:
	default:
	}
}

func (d *sessionDriver) applyTreeProjectionLocked() error {
	if tree := d.treeProjection.Swap(nil); tree != nil {
		if prev := d.sess.GetSubagentTree(); prev != nil && subagentSnapshotsEqual(*prev, *tree) {
			return nil
		}
		d.sess.SetSubagentTree(tree)
		d.events.Publish(d.identityID, SubagentTree(*tree))
	}
	return nil
}

func subagentSnapshotsEqual(a, b subagent.Snapshot) bool {
	if a.Version != b.Version || a.Durability != b.Durability || a.Root != b.Root || len(a.Nodes) != len(b.Nodes) {
		return false
	}
	for i := range a.Nodes {
		if !subagentNodeSnapshotsEqual(a.Nodes[i], b.Nodes[i]) {
			return false
		}
	}
	return true
}

func subagentNodeSnapshotsEqual(a, b subagent.NodeSnapshot) bool {
	if a.Node.ID != b.Node.ID ||
		a.Node.Agent != b.Node.Agent ||
		a.Node.Name != b.Node.Name ||
		a.Node.Description != b.Node.Description ||
		a.Node.Parent != b.Node.Parent ||
		a.Node.SessionID != b.Node.SessionID ||
		a.Node.Task != b.Node.Task ||
		a.Node.State != b.Node.State ||
		a.Node.NeedsAttention != b.Node.NeedsAttention ||
		a.Node.WaitingOn != b.Node.WaitingOn ||
		a.Node.AttentionID != b.Node.AttentionID ||
		a.Node.Error != b.Node.Error ||
		a.Node.Cost != b.Node.Cost ||
		a.Node.InputTokens != b.Node.InputTokens ||
		a.Node.OutputTokens != b.Node.OutputTokens ||
		a.Node.ToolCalls != b.Node.ToolCalls ||
		a.Node.BackgroundProcesses != b.Node.BackgroundProcesses ||
		!a.Node.CreatedAt.Equal(b.Node.CreatedAt) ||
		!a.Node.UpdatedAt.Equal(b.Node.UpdatedAt) ||
		len(a.Children) != len(b.Children) {
		return false
	}
	for i := range a.Children {
		if !subagentNodeSnapshotsEqual(a.Children[i], b.Children[i]) {
			return false
		}
	}
	return true
}
