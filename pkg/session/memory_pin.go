package session

import (
	"slices"

	"github.com/docker/docker-agent/pkg/agent"
)

// maxRecallPins bounds retained pin history. Older entries only serve forks
// branched before a later compaction, so dropping them degrades to no pin.
const (
	maxRecallPins = 32
	// currentRecallPinVersion gates pin rendering across curated-scope
	// isolation boundaries so legacy unversioned (version 0) pins captured
	// from shared workspace facts are never rendered.
	currentRecallPinVersion = 2
)

// RecallPin is recalled memory frozen into the prompt prefix of one agent for
// one compaction epoch. Pins are captured only by the runtime: once when a new
// session (including a branch or fork) is created, and atomically with each
// runtime compaction summary. They are never refreshed on agent switch or
// reload, so the cached prefix stays byte-stable until compaction rewrites it.
//
// A pin renders only for the session, agent identity, and trusted recall
// binding (Namespace, PolicyID) it was captured under, so a copied, replaced,
// or rebound pin is inert rather than leaking another thread's memory.
type RecallPin struct {
	SessionID string `json:"session_id"`
	AgentID   string `json:"agent_id,omitempty"`
	AgentName string `json:"agent_name"`
	Namespace string `json:"namespace"`
	PolicyID  string `json:"policy_id"`
	// EpochStart is the index of the summary item that opened this epoch, or
	// -1 for the pin captured at session start.
	EpochStart int    `json:"epoch_start"`
	Version    int    `json:"version,omitempty"`
	Scope      string `json:"scope,omitempty"`
	Content    string `json:"content,omitempty"`
}

// RecallPinsSnapshot returns a copy of the retained pins.
func (s *Session) RecallPinsSnapshot() []RecallPin {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.RecallPins)
}

// RecallPinBinding reports the agent's trusted recall binding. ok is false
// unless the agent opted into curated context extraction; chat-history-only
// or read-only search configurations never receive an injected pin.
func RecallPinBinding(a *agent.Agent) (namespace, policyID string, ok bool) {
	if a == nil {
		return "", "", false
	}
	rc := a.Recall()
	if rc == nil || rc.Store == nil || rc.ExtractionModel == nil {
		return "", "", false
	}
	return rc.Namespace, rc.PolicyID, true
}

// CanCaptureInitialRecallPin reports whether this session owns no pin yet.
// Pins copied from another session never count as owned.
func (s *Session) CanCaptureInitialRecallPin() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.canCaptureInitialRecallPinLocked()
}

func (s *Session) canCaptureInitialRecallPinLocked() bool {
	for _, pin := range s.RecallPins {
		if pin.SessionID == s.ID {
			return false
		}
	}
	return true
}

// CaptureInitialRecallPin installs the creation-time pin, discarding any
// foreign pins. It refuses once this session owns a pin, so a reload, restore,
// or agent switch can never rewrite an established prefix. Callers capture
// only for newly created sessions.
func (s *Session) CaptureInitialRecallPin(pin RecallPin) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.canCaptureInitialRecallPinLocked() {
		return false
	}
	pin.SessionID = s.ID
	pin.EpochStart = -1
	pin.Version = currentRecallPinVersion
	s.RecallPins = []RecallPin{pin}
	return true
}

// WithRecallPin attaches a pin that becomes effective atomically with this
// compaction summary item, through every ApplyCompaction/PersistCompaction
// path. The pin itself is never stored on the item.
func (si Item) WithRecallPin(pin RecallPin) Item {
	si.recallPin = &pin
	return si
}

// HasRecallPin reports whether a compaction item carries a pending pin.
func (si Item) HasRecallPin() bool { return si.recallPin != nil }

// takeRecallPinLocked moves a compaction item's pending pin into the session at
// the summary's position and returns the item stripped of it.
func (s *Session) takeRecallPinLocked(item Item) Item {
	if item.recallPin == nil {
		return item
	}
	pin := *item.recallPin
	item.recallPin = nil
	if item.Summary == "" {
		return item
	}
	pin.SessionID = s.ID
	pin.EpochStart = len(s.Messages)
	pin.Version = currentRecallPinVersion
	s.RecallPins = slices.DeleteFunc(s.RecallPins, func(p RecallPin) bool { return p.SessionID != s.ID })
	s.RecallPins = append(s.RecallPins, pin)
	if extra := len(s.RecallPins) - maxRecallPins; extra > 0 {
		s.RecallPins = slices.Delete(s.RecallPins, 0, extra)
	}
	return item
}

// recallPinContentLocked selects the latest pin visible within itemCount
// history items that matches this session, the agent's identity, and its
// current trusted recall binding. When the session's active identity is the
// agent, a stable agent ID takes precedence so renames keep their pin.
func (s *Session) recallPinContentLocked(a *agent.Agent, itemCount int) string {
	namespace, policyID, ok := RecallPinBinding(a)
	if !ok {
		return ""
	}
	agentName := a.Name()
	byID := s.AgentID != "" && s.AgentName == agentName
	for i := range slices.Backward(s.RecallPins) {
		pin := s.RecallPins[i]
		if pin.SessionID != s.ID || pin.Version != currentRecallPinVersion || pin.EpochStart >= itemCount || pin.Namespace != namespace || pin.PolicyID != policyID {
			continue
		}
		matches := pin.AgentName == agentName
		if byID && pin.AgentID != "" {
			matches = pin.AgentID == s.AgentID
		}
		if matches {
			return pin.Content
		}
	}
	return ""
}

func (s *Session) recallPinContent(a *agent.Agent, itemCount int) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.recallPinContentLocked(a, itemCount)
}
