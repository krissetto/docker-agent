package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/harness"
	"github.com/docker/docker-agent/pkg/session"
)

// harnessSessionCloseTimeout bounds closing one live harness session.
const harnessSessionCloseTimeout = 5 * time.Second

// harnessSessionKey identifies one live harness conversation within a session driver.
type harnessSessionKey struct{ agent, identity string }

// liveHarnessSession is a harness.Session owned by exactly one session driver.
type liveHarnessSession struct {
	key     harnessSessionKey
	session harness.Session
	// cost is the last cumulative SessionCost reported, the baseline for the next turn's charge.
	cost *float64
	// busy marks the owning turn's Prompt; a second concurrent turn is refused rather than interleaved.
	busy bool
}

// harnessSessions holds the live harness sessions of one session driver. The
// driver owns the transports (processes) through these sessions; turns only
// borrow them. Stop detaches them, owner closure seals the set.
type harnessSessions struct {
	mu     sync.Mutex
	live   map[harnessSessionKey]*liveHarnessSession
	epoch  uint64 // bumped by every detach; Opens that straddle one are discarded
	sealed bool
}

var errHarnessSessionsSealed = errors.New("harness sessions are closed")

func (s *harnessSessions) begin() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.epoch
}

// borrow returns the live session for key, dropping one whose transport died.
// Superseded or dead sessions are removed and returned for the caller to close.
func (s *harnessSessions) borrow(key harnessSessionKey) (*liveHarnessSession, []*liveHarnessSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sealed {
		return nil, nil, errHarnessSessionsSealed
	}
	var stale []*liveHarnessSession
	for k, other := range s.live {
		// A changed launch fingerprint (command, preset, working dir) supersedes the old transport.
		if k.agent == key.agent && k != key && !other.busy {
			delete(s.live, k)
			stale = append(stale, other)
		}
	}
	l := s.live[key]
	if l == nil {
		return nil, stale, nil
	}
	if l.busy {
		return nil, stale, fmt.Errorf("harness session for agent %s is already running a prompt", key.agent)
	}
	select {
	case <-l.session.Done():
		delete(s.live, key)
		return nil, append(stale, l), nil
	default:
	}
	l.busy = true
	return l, stale, nil
}

// adopt installs a freshly opened session unless a detach happened since epoch.
func (s *harnessSessions) adopt(epoch uint64, l *liveHarnessSession) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sealed {
		return errHarnessSessionsSealed
	}
	if s.epoch != epoch {
		return ErrSessionStopped
	}
	if s.live == nil {
		s.live = map[harnessSessionKey]*liveHarnessSession{}
	}
	l.busy = true
	s.live[l.key] = l
	return nil
}

// release returns a borrowed session; owned reports whether it is still held by the driver.
func (s *harnessSessions) release(l *liveHarnessSession, drop bool) (owned bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l.busy = false
	if s.live[l.key] != l {
		return false
	}
	if drop {
		delete(s.live, l.key)
		return false
	}
	return true
}

func (s *harnessSessions) detach(seal bool) []*liveHarnessSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.epoch++
	s.sealed = s.sealed || seal
	out := make([]*liveHarnessSession, 0, len(s.live))
	for _, l := range s.live {
		out = append(out, l)
	}
	s.live = nil
	return out
}

func closeHarnessSessions(ctx context.Context, sessions []*liveHarnessSession) {
	var wg sync.WaitGroup
	for _, l := range sessions {
		wg.Go(func() { closeHarnessSession(ctx, l.session) })
	}
	wg.Wait()
}

func closeHarnessSession(ctx context.Context, s harness.Session) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), harnessSessionCloseTimeout)
	defer cancel()
	if err := s.Close(ctx); err != nil {
		slog.DebugContext(ctx, "Closing harness session failed", "harness_session_id", s.ID(), "error", err)
	}
}

// stopHarnessSessionsLocked detaches the driver's live harness sessions on a
// stop and closes them in the background; the driver lock may be held. A
// later turn reopens them by resuming their persisted external IDs.
// The close joins the driver's work group, so a stop or retirement waiting for
// the driver to drain also waits for the transports to exit.
func (d *sessionDriver) stopHarnessSessionsLocked() {
	if sessions := d.harnessSessions.detach(false); len(sessions) > 0 {
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			closeHarnessSessions(d.r.lifetime(), sessions)
		}()
	}
}

// closeHarnessSessions seals the set and synchronously closes every live session.
func (d *sessionDriver) closeHarnessSessions() {
	closeHarnessSessions(d.r.lifetime(), d.harnessSessions.detach(true))
}

// useHarnessSessions reports whether cfg runs through a persistent session transport.
func useHarnessSessions(cfg *latest.HarnessConfig, provider harness.Provider) (harness.SessionOpener, bool) {
	if !cfg.IsACP() {
		return nil, false
	}
	opener, ok := provider.(harness.SessionOpener)
	return opener, ok
}

// borrowedHarnessSession is a session leased to one turn, returned by finish.
type borrowedHarnessSession struct {
	owner     *harnessSessions // nil for an ephemeral, per-turn session
	live      *liveHarnessSession
	cold      bool // opened this turn
	ephemeral bool
}

func (b *borrowedHarnessSession) finish(ctx context.Context, dropped bool) {
	if b.ephemeral {
		closeHarnessSession(ctx, b.live.session)
		return
	}
	select {
	case <-b.live.session.Done():
		dropped = true
	default:
	}
	if !b.owner.release(b.live, dropped) {
		closeHarnessSession(ctx, b.live.session)
	}
}

// acquireHarnessSession returns the live session of the turn's owning driver,
// opening (or resuming externalID) on the session's working directory when none
// is live. A persisted externalID that fails to resume is a visible error: a
// fresh conversation would silently lose the harness's history.
func (r *LocalRuntime) acquireHarnessSession(ctx context.Context, sess *session.Session, a *agent.Agent, opener harness.SessionOpener, binding harnessBinding, externalID string) (*borrowedHarnessSession, error) {
	key := harnessSessionKey{agent: a.Name(), identity: binding.fingerprint}
	var owner *harnessSessions
	if identity, ok := ctx.Value(executionIdentityKey{}).(executionIdentity); ok && identity.driver != nil && identity.driver.identityID == sess.ID {
		owner = &identity.driver.harnessSessions
	}
	var epoch uint64
	if owner != nil {
		epoch = owner.begin()
		live, stale, err := owner.borrow(key)
		closeHarnessSessions(ctx, stale)
		if err != nil {
			return nil, err
		}
		if live != nil {
			return &borrowedHarnessSession{owner: owner, live: live}, nil
		}
	}
	opened, err := opener.Open(ctx, harness.OpenRequest{WorkingDir: binding.workingDir, ExternalID: externalID})
	if err != nil {
		if externalID != "" {
			return nil, fmt.Errorf("cannot resume harness session %s: %w", externalID, err)
		}
		return nil, fmt.Errorf("cannot start harness session: %w", err)
	}
	live := &liveHarnessSession{key: key, session: opened, cost: harnessCostBaseline(sess, binding, externalID)}
	if owner == nil {
		return &borrowedHarnessSession{live: live, cold: true, ephemeral: true}, nil
	}
	if err := owner.adopt(epoch, live); err != nil {
		closeHarnessSession(ctx, opened)
		return nil, err
	}
	return &borrowedHarnessSession{owner: owner, live: live, cold: true}, nil
}

// harnessWorkingDir is the session's workspace root, falling back to the
// runtime's and then the process working directory.
func (r *LocalRuntime) harnessWorkingDir(ctx context.Context, sess *session.Session) string {
	if dir, err := session.ResolveWorkingDir(ctx, sess, r.sessionLookup()); err == nil && dir != "" {
		return dir
	}
	if r.workingDir != "" {
		return r.workingDir
	}
	dir, _ := os.Getwd()
	return dir
}

// harnessBinding is where one agent's harness conversation lives: the durable
// attribute holding its external ID and, for session transports, the launch
// fingerprint and working directory of the live transport.
type harnessBinding struct {
	attribute   string
	fingerprint string
	workingDir  string
}

// harnessBindingFor keeps legacy CLI harness keys unchanged. ACP keys add a
// digest of the launch (preset, command, argv) and the resolved working dir, so
// two custom commands never share a conversation and no argv leaks into keys.
func (r *LocalRuntime) harnessBindingFor(ctx context.Context, sess *session.Session, a *agent.Agent, cfg *latest.HarnessConfig) harnessBinding {
	if !cfg.IsACP() {
		return harnessBinding{attribute: harnessSessionAttributeKey(sess, a)}
	}
	dir := r.harnessWorkingDir(ctx, sess)
	launch, _ := json.Marshal(struct {
		Preset, Command, Dir string
		Args                 []string
	}{cfg.Preset, cfg.Command, dir, cfg.Args})
	sum := sha256.Sum256(launch)
	fingerprint := hex.EncodeToString(sum[:12])
	return harnessBinding{
		attribute:   fmt.Sprintf("docker-agent.harness.session.%s.%s.%s.%s", sess.ID, a.Name(), cfg.Identity(), fingerprint),
		fingerprint: fingerprint,
		workingDir:  dir,
	}
}

func (b harnessBinding) costAttribute() string { return b.attribute + ".cost" }

// harnessCostBaseline is the cumulative cost already charged for a session:
// zero for a new conversation, the persisted figure for a resumed one, nil
// when a resumed conversation's baseline is unknown.
func harnessCostBaseline(sess *session.Session, binding harnessBinding, externalID string) *float64 {
	if externalID == "" {
		zero := 0.0
		return &zero
	}
	raw, ok := sess.AttributesSnapshot()[binding.costAttribute()]
	if !ok {
		return nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return nil
	}
	return &v
}

// harnessTurnCost converts a cumulative session cost into this turn's charge.
// It returns false when the charge cannot be determined honestly.
func harnessTurnCost(baseline, cumulative *float64) (float64, bool) {
	if cumulative == nil || baseline == nil || *cumulative < *baseline {
		return 0, false
	}
	return *cumulative - *baseline, true
}

// mergeHarnessContext keeps turn's values (execution identity) and is done when
// either turn or rpc is done.
func mergeHarnessContext(turn, rpc context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(turn))
	stopTurn := context.AfterFunc(turn, func() { cancel(context.Cause(turn)) })
	stopRPC := context.AfterFunc(rpc, func() { cancel(context.Cause(rpc)) })
	return ctx, func() {
		stopTurn()
		stopRPC()
		cancel(context.Canceled)
	}
}

// harnessStopCancelled is the ACP stop reason of a canceled prompt.
const harnessStopCancelled = "cancelled"

func harnessFinishReason(stopReason string) chat.FinishReason {
	switch stopReason {
	case "max_tokens", "max_turn_requests":
		return chat.FinishReasonLength
	case "refusal":
		return chat.FinishReasonRefusal
	default:
		return chat.FinishReasonStop
	}
}

// promptHarnessSession runs one prompt. The TurnHost callbacks are bound to
// this turn: events are serialized into handle, permission requests are
// decided under the turn's execution identity, and both expire on return.
func (r *LocalRuntime) promptHarnessSession(ctx context.Context, sess *session.Session, a *agent.Agent, hs harness.Session, prompt string, events EventSink, handle func(harness.Event)) error {
	var mu sync.Mutex
	expired := false
	host := harness.TurnHost{
		Event: func(ev harness.Event) {
			mu.Lock()
			defer mu.Unlock()
			if !expired {
				handle(ev)
			}
		},
		RequestPermission: func(rpc context.Context, req harness.PermissionRequest) (harness.PermissionDecision, error) {
			mu.Lock()
			done := expired
			mu.Unlock()
			if done {
				return harness.Cancelled, nil
			}
			merged, cancel := mergeHarnessContext(ctx, rpc)
			defer cancel()
			return r.harnessPermission(merged, sess, a, events, req)
		},
	}
	err := hs.Prompt(ctx, prompt, host)
	mu.Lock()
	expired = true
	mu.Unlock()
	return err
}

// harnessOutputDelta returns what next adds to the output already shown.
// Drivers may report cumulative snapshots or chunks; both render once.
func harnessOutputDelta(shown, next string) string {
	if shown != "" && strings.HasPrefix(next, shown) {
		return next[len(shown):]
	}
	if next == shown {
		return ""
	}
	return next
}

func (r *LocalRuntime) rememberHarnessCost(ctx context.Context, sess *session.Session, a *agent.Agent, binding harnessBinding, cumulative float64) {
	value := strconv.FormatFloat(cumulative, 'g', -1, 64)
	if sess.AttributesSnapshot()[binding.costAttribute()] == value {
		return
	}
	if err := r.commitSessionAttribute(context.WithoutCancel(ctx), sess, binding.costAttribute(), value); err != nil {
		slog.WarnContext(ctx, "Failed to persist harness session cost", "session_id", sess.ID, "agent", a.Name(), "error", err)
	}
}
