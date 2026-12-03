package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/session"
)

// Claim keys identify the source's configured worker; data scopes additionally include
// the session's workspace. Client-provided metadata is never a namespace grant.
func recallDigest(parts ...string) string {
	b, _ := json.Marshal(parts)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func recallPolicyID(a *agent.Agent) string {
	if a == nil || a.Recall() == nil {
		return ""
	}
	c := a.Recall()
	model := func(p provider.Provider) string {
		if p == nil {
			return ""
		}
		return p.ID().String()
	}
	return recallDigest("recall-policy-v1", c.Namespace, c.PolicyID, a.Name(), model(c.ExtractionModel), model(c.EmbeddingModel), strconv.FormatBool(c.IndexChatHistory), strconv.FormatBool(c.CrossThread))
}

func recallCrossScope(s *session.Session, a *agent.Agent) bool {
	if s == nil || a == nil || a.Recall() == nil || a.Recall().Namespace == "" {
		return false
	}
	dir := s.WorkingDir
	return filepath.IsAbs(dir) && filepath.Clean(dir) == dir && dir == strings.TrimSpace(dir) && !strings.ContainsRune(dir, 0)
}

func recallScope(s *session.Session, a *agent.Agent) string {
	if s == nil || s.ID == "" || a == nil || a.Recall() == nil {
		return ""
	}
	if !recallCrossScope(s, a) {
		return recallDigest("recall-thread-v1", a.Recall().Namespace, s.ID)
	}
	return recallDigest("recall-workspace-v1", a.Recall().Namespace, s.WorkingDir)
}

// recallFactScope isolates curated context and long-term facts per agent by
// deriving from the validated chat scope and exact agent name. Legacy facts
// written under the old shared workspace scope are intentionally not read so
// pre-isolation cross-agent facts cannot leak.
func recallFactScope(s *session.Session, a *agent.Agent) string {
	base := recallScope(s, a)
	if base == "" || a == nil || a.Name() == "" {
		return ""
	}
	return recallDigest("recall-fact-v1", base, a.Name())
}

type recallJobMetadata struct {
	Scope               string `json:"scope"`
	AgentName           string `json:"agent_name"`
	PolicyID            string `json:"policy_id"`
	EnvironmentRevision string `json:"environment_revision,omitempty"`
	Outcome             string `json:"outcome"`
	Extract             bool   `json:"extract"`
	Index               bool   `json:"index"`
}

// Row receipts identify the generation's output even when later queued inputs
// already have transcript positions. Only IDs are retained until settlement.
type recallTurnCapture struct {
	agent                      *agent.Agent
	scope, policy, environment string
	human, retry               bool
	rows                       map[int64]struct{}
}

func (d *sessionDriver) beginRecallTurnLocked(head QueuedMessage) {
	d.recallTurn = nil
	if d.sess == nil || d.r == nil {
		return
	}
	if _, ok := d.r.sessionStore.(session.RecallOutboxStore); !ok {
		return
	}
	tm := d.r.team
	var rev string
	if d.runEnvironment != nil {
		env := d.runEnvironment.Environment()
		tm, rev = env.Team(), env.RevisionID()
	}
	if tm == nil {
		return
	}
	var a *agent.Agent
	if d.sess.AgentID != "" || d.sess.AgentName != "" {
		a, _, _ = resolveAgentIdentity(tm, d.sess.AgentID, d.sess.AgentName)
	} else {
		a, _ = tm.DefaultAgent()
	}
	if a == nil {
		return
	}
	c := a.Recall()
	if c == nil || c.Store == nil || (!c.IndexChatHistory && c.ExtractionModel == nil) {
		return
	}
	d.recallTurn = &recallTurnCapture{agent: a, scope: recallScope(d.sess, a), policy: recallPolicyID(a), environment: rev, human: normalizedInputOrigin(head.InputOrigin) == session.InputOriginUser, retry: head.Retry, rows: make(map[int64]struct{})}
}

func (d *sessionDriver) captureRecallRowLocked(msg *session.Message, id int64) {
	c := d.recallTurn
	if c == nil || msg == nil || id <= 0 || msg.Pending || msg.Implicit || msg.DisplayOnly {
		return
	}
	switch msg.Message.Role {
	case chat.MessageRoleUser:
		if msg.InputOrigin != session.InputOriginUser && msg.InputOrigin != session.InputOriginAgent {
			return
		}
	case chat.MessageRoleAssistant:
		if msg.AgentName != "" && msg.AgentName != c.agent.Name() {
			return
		}
	default:
		return
	}
	c.rows[id] = struct{}{}
}

func legacyRecallPrefix(id string) string { return "legacy-input/" + recallDigest(id) + "/" }

// Only the store's admitted child edge can authorize a parent task. Resolve it
// off the owner lane; a caller-provided ParentID alone is not a grant.
func recallChildForTurn(ctx context.Context, store session.Store, snapshot *session.Session) (session.ChildRecord, error) {
	if snapshot.AsyncSubagent && snapshot.ParentID != "" {
		if reader, ok := store.(session.ChildRecordReader); ok {
			child, err := reader.LoadChild(ctx, snapshot.ID)
			if err != nil && !errors.Is(err, session.ErrNotFound) {
				return session.ChildRecord{}, err
			}
			if err == nil && child.Node.SessionID == snapshot.ID && child.ParentSessionID == snapshot.ParentID {
				return child, nil
			}
		}
	}
	return session.ChildRecord{}, nil
}

func (c *recallTurnCapture) snapshot() *recallTurnCapture {
	if c == nil {
		return nil
	}
	snapshot := *c
	snapshot.rows = maps.Clone(c.rows)
	return &snapshot
}

func (c *recallTurnCapture) descriptors(child session.ChildRecord, snapshot *session.Session, request string, consumed []string, outcome TurnOutcome) []session.RecallWorkDescriptor {
	if c == nil {
		return nil
	}
	inputs := map[string][]session.RecallSourceRef{}
	var order []string
	var answers []session.RecallSourceRef
	selected := make(map[string]bool, len(consumed)+1)
	for _, id := range consumed {
		selected[id] = true
	}
	if request != "" {
		selected[request] = true
	}
	legacyPrefix := ""
	for _, it := range snapshot.Messages {
		if m := it.Message; m != nil && request != "" && m.TurnID == request && m.InputMode == "legacy_run" && !m.Pending {
			legacyPrefix = legacyRecallPrefix(request)
			break
		}
	}
	for _, it := range snapshot.Messages {
		m := it.Message
		if m == nil || m.ID <= 0 || m.Pending || m.Implicit || m.DisplayOnly {
			continue
		}
		_, received := c.rows[m.ID]
		switch m.Message.Role {
		case chat.MessageRoleUser:
			isLegacy := legacyPrefix != "" && strings.HasPrefix(m.Message.MessageID, legacyPrefix)
			if !received && !selected[m.TurnID] && !isLegacy {
				continue
			}
			hash := child.RecallMessageContentHash(m)
			if hash == "" {
				continue
			}
			id := m.TurnID
			if isLegacy {
				id = request
			}
			if id == "" {
				id = "row:" + strconv.FormatInt(m.ID, 10)
			}
			if _, ok := inputs[id]; !ok {
				order = append(order, id)
			}
			inputs[id] = append(inputs[id], session.RecallSourceRef{SessionID: snapshot.ID, MessageID: m.ID, ContentHash: hash, Revision: 1})
		case chat.MessageRoleAssistant:
			if !received {
				continue
			}
			hash := child.RecallMessageContentHash(m)
			if hash == "" {
				continue
			}
			answers = append(answers, session.RecallSourceRef{SessionID: snapshot.ID, MessageID: m.ID, ContentHash: hash, Revision: 1})
		}
	}
	if len(order) == 0 && c.human && c.retry && len(answers) > 0 {
		order = append(order, request)
	}
	var jobs []session.RecallWorkDescriptor
	for _, id := range order {
		cset := c.agent.Recall()
		meta := recallJobMetadata{Scope: c.scope, AgentName: c.agent.Name(), PolicyID: c.policy, EnvironmentRevision: c.environment, Outcome: string(outcome), Extract: cset.ExtractionModel != nil && len(inputs[id]) > 0, Index: cset.IndexChatHistory}
		if !meta.Extract && !meta.Index {
			continue
		}
		refs := slices.Clone(inputs[id])
		if outcome == TurnCompleted {
			refs = append(refs, answers...)
		}
		if len(refs) == 0 {
			continue
		}
		data, _ := json.Marshal(meta)
		jobs = append(jobs, session.RecallWorkDescriptor{JobID: recallDigest("recall-job-v1", c.policy, snapshot.ID, id), ScopeKey: c.policy, SessionID: snapshot.ID, Kind: session.RecallJobKindIndex, TurnID: id, SourceRefs: refs, MetadataJSON: string(data)})
	}
	return jobs
}
