package runtime

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker-agent/pkg/api"
	"github.com/docker/docker-agent/pkg/effort"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/sessiontitle"
	"github.com/docker/docker-agent/pkg/skills"
	"github.com/docker/docker-agent/pkg/subagent"
	"github.com/docker/docker-agent/pkg/tools"
	skillstool "github.com/docker/docker-agent/pkg/tools/builtin/skills"
)

const sessionWireVersion = api.SessionAPIVersion

// SessionTransport is the first-party session-v2 HTTP transport. It is a
// borrowed registry: closing an observation never stops server-side execution.
type SessionTransport struct {
	client                 *Client
	source                 string
	selectedSessionHistory bool
}

// SessionTransportOption fixes transport identity at construction.
type SessionTransportOption func(*SessionTransport)

// WithSessionTransportSource selects the serve-api source used for every session
// created through this registry. Source identity is immutable and independent
// from agent/model binding.
func WithSessionTransportSource(source string) SessionTransportOption {
	return func(runtime *SessionTransport) { runtime.source = source }
}

func NewSessionTransport(client *Client, opts ...SessionTransportOption) (*SessionTransport, error) {
	if client == nil {
		return nil, errors.New("client cannot be nil")
	}
	runtime := &SessionTransport{client: client}
	for _, opt := range opts {
		opt(runtime)
	}
	return runtime, nil
}

func (r *SessionTransport) CreateSession(ctx context.Context, sess *session.Session, binding SessionBinding) (SessionHandle, error) {
	handle, _, err := r.createSession(ctx, sess, binding, "", false)
	return handle, err
}

// CreateSessionView returns the server's canonical session alongside its handle.
// Older servers omit the requested projection, so read the snapshot only then.
func (r *SessionTransport) CreateSessionView(ctx context.Context, sess *session.Session, binding SessionBinding) (SessionHandle, *session.Session, error) {
	handle, created, err := r.createSession(ctx, sess, binding, "", true)
	if err == nil && created == nil {
		created, err = handle.Snapshot(ctx)
	}
	return handle, created, err
}

func (r *SessionTransport) createSession(ctx context.Context, sess *session.Session, binding SessionBinding, desiredID string, withView bool) (SessionHandle, *session.Session, error) {
	if sess == nil {
		return nil, nil, &SessionError{Kind: SessionErrorInvalid, Operation: "create_session"}
	}
	template := sess.Clone()
	request := api.SessionCreateRequest{
		SessionID: desiredID,
		Source:    r.source, AgentName: binding.AgentName, Model: binding.Model,
		Title: template.Title, ParentSessionID: binding.ParentSessionID,
		WorkingDir: template.WorkingDir, SafetyPolicy: template.SafetyPolicy,
		ToolsApproved: template.ToolsApproved, Permissions: template.Permissions,
	}
	endpoint := api.SessionAPIPath
	if withView {
		endpoint += "?view=created"
	}
	var result api.SessionCreated
	if err := r.client.sessionJSON(ctx, http.MethodPost, endpoint, request, &result); err != nil {
		return nil, nil, err
	}
	if result.SessionID == "" {
		return nil, nil, errors.New("session create response has empty session_id")
	}
	if desiredID != "" && result.SessionID != desiredID {
		return nil, nil, errors.New("session create response differs from requested session_id")
	}
	if result.Session != nil {
		if result.Session.ID != result.SessionID {
			return nil, nil, errors.New("session create projection differs from response session_id")
		}
		result.Session.AgentName = result.AgentName
		result.Session.ParentID = result.ParentSessionID
	}
	return &remoteSession{runtime: r, sessionID: result.SessionID, metadata: remoteSessionMetadata(result.SessionMetadata).runtime()}, result.Session, nil
}

func (r *SessionTransport) SessionByID(id string) (SessionHandle, error) {
	if id == "" {
		return nil, &SessionError{Kind: SessionErrorInvalid, Operation: "lookup"}
	}
	return &remoteSession{runtime: r, sessionID: id, metadata: SessionMetadata{SessionID: id}}, nil
}

func (r *SessionTransport) SwitchAgent(ctx context.Context, sessionID, targetAgent string) (SessionHandle, *session.Session, error) {
	var response struct {
		Metadata remoteSessionMetadata `json:"metadata"`
		Session  *session.Session      `json:"session"`
	}
	if err := r.client.sessionJSON(ctx, http.MethodPost, api.SessionAPIPath+"/"+url.PathEscape(sessionID)+"/switch-agent", struct {
		AgentName string `json:"agent_name"`
	}{targetAgent}, &response); err != nil {
		return nil, nil, err
	}
	if response.Session == nil {
		return nil, nil, errors.New("switch-agent response has no session")
	}
	return &remoteSession{runtime: r, sessionID: response.Metadata.SessionID, metadata: response.Metadata.runtime()}, response.Session, nil
}

func (r *SessionTransport) DeleteSession(ctx context.Context, id string) error {
	return r.client.sessionJSON(ctx, http.MethodDelete, api.SessionAPIPath+"/"+url.PathEscape(id), nil, nil)
}

func (r *SessionTransport) ListSessions(ctx context.Context) ([]SessionCatalogEntry, error) {
	query := url.Values{"limit": {strconv.Itoa(api.SessionCatalogDefaultLimit)}}
	out := make([]SessionCatalogEntry, 0)
	seenIDs, seenCursors := map[string]bool{}, map[string]bool{}
	for {
		var catalog api.SessionCatalog[SessionState]
		if err := r.client.sessionJSON(ctx, http.MethodGet, api.SessionAPIPath+"?"+query.Encode(), nil, &catalog); err != nil {
			return nil, err
		}
		if catalog.Version != sessionWireVersion {
			return nil, fmt.Errorf("unsupported session catalog version %d (expected %d)", catalog.Version, sessionWireVersion)
		}
		for _, row := range catalog.Sessions {
			if row.SessionID == "" || seenIDs[row.SessionID] {
				return nil, errors.New("invalid or duplicate session catalog identity")
			}
			seenIDs[row.SessionID] = true
			var createdAt time.Time
			if row.CreatedAt != "" {
				var err error
				createdAt, err = time.Parse(time.RFC3339Nano, row.CreatedAt)
				if err != nil {
					return nil, fmt.Errorf("invalid session catalog creation time: %w", err)
				}
			}
			out = append(out, SessionCatalogEntry{SessionID: row.SessionID, Title: row.Title, AgentName: row.AgentName, UpdatedAt: row.UpdatedAt, CreatedAt: createdAt, Starred: row.Starred, Loadable: row.Loadable, NumMessages: row.NumMessages, Cost: row.Cost, WorkingDir: row.WorkingDir})
		}
		if err := advanceSessionCatalog(query, seenCursors, catalog.NextCursor, len(catalog.Sessions)); err != nil {
			return nil, err
		}
		if catalog.NextCursor == "" {
			return out, nil
		}
	}
}

// ListSessionSummaries explicitly negotiates the metadata view. An older
// server's transcript catalog is not accepted as a silent fallback. All pages
// are required: any later failure discards the incomplete listing.
func (r *SessionTransport) ListSessionSummaries(ctx context.Context, options SessionSummaryOptions) ([]SessionSummaryEntry, error) {
	query := url.Values{"view": {"summary"}, "include_children": {strconv.FormatBool(options.IncludeChildren)}, "limit": {strconv.Itoa(api.SessionCatalogDefaultLimit)}}
	var out []SessionSummaryEntry
	seenIDs, seenCursors := map[string]bool{}, map[string]bool{}
	for {
		var catalog api.SessionSummaryCatalog[SessionSummaryEntry]
		if err := r.client.sessionJSON(ctx, http.MethodGet, api.SessionAPIPath+"?"+query.Encode(), nil, &catalog); err != nil {
			return nil, err
		}
		if catalog.Version != sessionWireVersion || catalog.View != "summary" {
			return nil, UnsupportedSessionOperation("", "session_summaries")
		}
		for _, row := range catalog.Sessions {
			if row.SessionID == "" {
				return nil, errors.New("session summary is missing canonical identity")
			}
			if seenIDs[row.SessionID] {
				return nil, errors.New("duplicate session summary identity")
			}
			seenIDs[row.SessionID] = true
			if !options.IncludeChildren && row.ParentID != "" {
				return nil, errors.New("session summary exceeds requested scope")
			}
		}
		out = append(out, catalog.Sessions...)
		if err := advanceSessionCatalog(query, seenCursors, catalog.NextCursor, len(catalog.Sessions)); err != nil {
			return nil, err
		}
		if catalog.NextCursor == "" {
			return out, nil
		}
	}
}

// Cursors are opaque base64url tokens. Validate only their transport shape and
// progress; their contents and ordering belong to the server.
func advanceSessionCatalog(query url.Values, seen map[string]bool, cursor string, rows int) error {
	if cursor == "" {
		return nil
	}
	if rows == 0 || len(cursor) > 2048 || strings.IndexFunc(cursor, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_'
	}) >= 0 {
		return errors.New("invalid session catalog cursor or empty continuation page")
	}
	if seen[cursor] {
		return errors.New("repeated session catalog cursor")
	}
	seen[cursor] = true
	query.Set("cursor", cursor)
	return nil
}

func (r *SessionTransport) LoadSession(ctx context.Context, id string) (SessionHandle, *session.Session, error) {
	committed, err := OpenSessionView(ctx, r, id)
	return committed.SessionHandle, committed.Info.Session, err
}

type remoteSession struct {
	runtime   *SessionTransport
	sessionID string
	mu        sync.RWMutex
	metadata  SessionMetadata
}

func (s *remoteSession) ID() string { return s.sessionID }
func (s *remoteSession) AgentName() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.metadata.AgentName
}

func (s *remoteSession) Metadata() SessionMetadata {
	s.mu.RLock()
	defer s.mu.RUnlock()
	metadata := s.metadata
	metadata.ThinkingLevels = slices.Clone(metadata.ThinkingLevels)
	metadata.Capabilities.AvailableModels = slices.Clone(metadata.Capabilities.AvailableModels)
	return metadata
}

func (s *remoteSession) Submit(ctx context.Context, input TurnInput) (Submission, error) {
	return s.input(ctx, "submit", input)
}

func (s *remoteSession) Steer(ctx context.Context, input TurnInput) (Submission, error) {
	return s.input(ctx, "steer", input)
}

func (s *remoteSession) input(ctx context.Context, operation string, input TurnInput) (Submission, error) {
	request := api.SessionInputRequest{RequireIdle: input.RequireIdle, RequireApproval: input.RequireApproval, GenerateTitle: input.GenerateTitle, Content: input.Content, MultiContent: input.MultiContent, Mode: operation, RequestID: input.RequestID}
	var out api.SessionSubmission[SubmissionDisposition]
	err := s.runtime.client.sessionJSON(ctx, http.MethodPost, s.endpoint("messages"), request, &out)
	if err == nil && (out.SessionID != s.ID() || out.TurnID == "") {
		return Submission{}, fmt.Errorf("invalid session submission identity: session=%q turn=%q", out.SessionID, out.TurnID)
	}
	return Submission(out), err
}

func (s *remoteSession) Retry(ctx context.Context) (Submission, error) {
	var out api.SessionSubmission[SubmissionDisposition]
	err := s.runtime.client.sessionJSON(ctx, http.MethodPost, s.endpoint("retry"), struct{}{}, &out)
	if err == nil && (out.SessionID != s.ID() || out.TurnID == "") {
		return Submission{}, fmt.Errorf("invalid session retry identity: session=%q turn=%q", out.SessionID, out.TurnID)
	}
	return Submission(out), err
}

// ReadSessionSnapshot reads canonical state and outstanding correlated interactions.
func (c *Client) ReadSessionSnapshot(ctx context.Context, sessionID string) (SessionSnapshot, error) {
	var raw remoteSessionSnapshot
	if err := c.sessionJSON(ctx, http.MethodGet, api.SessionAPIPath+"/"+url.PathEscape(sessionID)+"/snapshot", nil, &raw); err != nil {
		return SessionSnapshot{}, err
	}
	decoded, err := c.decodeSessionSnapshot(raw)
	if err != nil {
		return SessionSnapshot{}, err
	}
	if decoded.Session.ID != sessionID {
		return SessionSnapshot{}, protocolError(errors.New("snapshot identity differs from requested session"))
	}
	return decoded, nil
}

func (s *remoteSession) Snapshot(ctx context.Context) (*session.Session, error) {
	snapshot, err := s.runtime.client.ReadSessionSnapshot(ctx, s.ID())
	return snapshot.Session, err
}

func (s *remoteSession) Hydrate(ctx context.Context) error {
	_, err := s.Status(ctx)
	return err
}

func (s *remoteSession) Status(ctx context.Context) (SessionStatus, error) {
	var out struct {
		Metadata remoteSessionMetadata           `json:"metadata"`
		Status   api.SessionStatus[SessionState] `json:"status"`
	}
	if err := s.runtime.client.sessionJSON(ctx, http.MethodGet, s.endpoint("status"), nil, &out); err != nil {
		return SessionStatus{}, err
	}
	if out.Status.SessionID != s.ID() || out.Metadata.SessionID != s.ID() {
		return SessionStatus{}, fmt.Errorf("invalid session status identity for %q", s.ID())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metadata = out.Metadata.runtime()
	return SessionStatus(out.Status), nil
}

func (s *remoteSession) Respond(ctx context.Context, response InteractionResponse) error {
	request := api.SessionResponseRequest[InteractionKind]{InteractionID: response.InteractionID, Kind: response.Kind, Confirmation: string(response.Resume.Type), Reason: response.Resume.Reason, ToolName: response.Resume.ToolName, ElicitationID: response.ElicitationID, Action: string(response.Elicitation.Action), Content: response.Elicitation.Content, ClientID: response.ClientID}
	return s.runtime.client.sessionJSON(ctx, http.MethodPost, s.endpoint("responses"), request, nil)
}

func (s *remoteSession) Edit(ctx context.Context, edit SessionEdit) (*session.Session, error) {
	var updated session.Session
	if err := s.runtime.client.sessionJSON(ctx, http.MethodPatch, api.SessionAPIPath+"/"+url.PathEscape(s.ID()), edit, &updated); err != nil {
		return nil, err
	}
	if updated.ID != s.ID() {
		return nil, errors.New("invalid session edit identity")
	}
	return &updated, nil
}

func (s *remoteSession) GenerateSessionTitle(ctx context.Context, generator *sessiontitle.Generator, messages []string, replace bool) error {
	if generator != nil {
		return sessionUnsupported(s.ID(), "generate_title_custom_provider")
	}
	return s.runtime.client.sessionJSON(ctx, http.MethodPost, s.endpoint("title"), struct {
		Messages []string `json:"messages"`
		Replace  bool     `json:"replace"`
	}{messages, replace}, nil)
}

func (s *remoteSession) UpdateTitle(ctx context.Context, title string) error {
	return s.runtime.client.sessionJSON(ctx, http.MethodPatch, s.endpoint("title"), struct {
		Title string `json:"title"`
	}{title}, nil)
}

func (s *remoteSession) Cancel(ctx context.Context, turnID string) (CancelResult, error) {
	var out CancelResult
	err := s.runtime.client.sessionJSON(ctx, http.MethodPost, s.endpoint("cancel"), api.SessionCancelRequest{TurnID: turnID}, &out)
	if err == nil && out.SessionID != s.ID() {
		return CancelResult{}, fmt.Errorf("invalid session cancel identity %q", out.SessionID)
	}
	return out, err
}

var _ PendingMessageCanceler = (*remoteSession)(nil)

func (s *remoteSession) CancelPendingMessage(ctx context.Context, turnID string) (bool, error) {
	if turnID == "" {
		return false, nil
	}
	// Re-negotiate before mutation: older peers may ignore pending_only.
	if _, err := s.Status(ctx); err != nil {
		return false, err
	}
	if !s.Metadata().Capabilities.PendingMessageRemoval {
		return false, sessionUnsupported(s.ID(), "cancel_pending_message")
	}
	var out CancelResult
	if err := s.runtime.client.sessionJSON(ctx, http.MethodPost, s.endpoint("cancel"), api.SessionCancelRequest{TurnID: turnID, PendingOnly: true}, &out); err != nil {
		return false, err
	}
	if out.SessionID != s.ID() || out.TurnID != turnID {
		return false, protocolError(errors.New("invalid pending message cancellation identity"))
	}
	switch out.Outcome {
	case CancelAccepted:
		return true, nil
	case CancelNotActive:
		return false, nil
	default:
		return false, protocolError(fmt.Errorf("invalid pending message cancellation outcome %q", out.Outcome))
	}
}

func (s *remoteSession) StopSubtree(ctx context.Context) error {
	if !s.Metadata().Capabilities.StopSubtree {
		return sessionUnsupported(s.ID(), "stop_subtree")
	}
	return s.runtime.client.sessionJSON(ctx, http.MethodPost, s.endpoint("stop-subtree"), nil, nil)
}

func (s *remoteSession) Release(context.Context) error { return nil }
func (s *remoteSession) Observe(ctx context.Context, options ObserveOptions) (Observation, error) {
	// Both the App tree watch and the tab's background-status feed borrow this handle.
	if s.runtime.selectedSessionHistory && options.Tree && options.OrderedTree && options.HistoryTail == nil {
		return s.observeTreeMetadata(ctx, options)
	}
	observation, err := s.runtime.client.attachSession(ctx, s.ID(), options)
	if options.HistoryTail != nil && unsupportedObservationProjection(err) {
		options.HistoryTail = nil
		return s.runtime.client.attachSession(ctx, s.ID(), options)
	}
	return observation, err
}

func (s *remoteSession) Compact(ctx context.Context, additionalPrompt string, _ EventSink) error {
	if !s.Metadata().Capabilities.Compaction {
		return sessionUnsupported(s.ID(), SessionOperationCompact)
	}
	return s.runtime.client.sessionJSON(ctx, http.MethodPost, s.endpoint("compact"), struct {
		AdditionalPrompt string `json:"additional_prompt,omitempty"`
	}{additionalPrompt}, nil)
}

func (s *remoteSession) CompactTarget(ctx context.Context, sessionID, additionalPrompt string, _ EventSink) error {
	if !s.Metadata().Capabilities.TargetCompaction {
		return sessionUnsupported(s.ID(), SessionOperationCompactTarget)
	}
	return s.runtime.client.sessionJSON(ctx, http.MethodPost, s.endpoint("compact/"+url.PathEscape(sessionID)), struct {
		AdditionalPrompt string `json:"additional_prompt,omitempty"`
	}{additionalPrompt}, nil)
}

func (s *remoteSession) AvailableModels(ctx context.Context) []ModelChoice {
	if !s.Metadata().Capabilities.ModelSwitching {
		return nil
	}
	var out []ModelChoice
	if err := s.runtime.client.sessionJSON(ctx, http.MethodGet, s.endpoint("models"), nil, &out); err != nil {
		return nil
	}
	return out
}

func (s *remoteSession) SetModel(ctx context.Context, modelRef string) error {
	if !s.Metadata().Capabilities.ModelSwitching {
		return sessionUnsupported(s.ID(), SessionOperationSetModel)
	}
	var metadata remoteSessionMetadata
	if err := s.runtime.client.sessionJSON(ctx, http.MethodPatch, s.endpoint("model"), struct {
		Model string `json:"model"`
	}{modelRef}, &metadata); err != nil {
		return err
	}
	s.mu.Lock()
	s.metadata = metadata.runtime()
	s.mu.Unlock()
	return s.refreshThinkingMetadata(ctx)
}

func (s *remoteSession) ThinkingLevels(ctx context.Context) []effort.Level {
	if !s.Metadata().Capabilities.ThinkingLevels {
		return nil
	}
	if err := s.refreshThinkingMetadata(ctx); err != nil {
		return nil
	}
	return slices.Clone(s.Metadata().ThinkingLevels)
}

func (s *remoteSession) CurrentThinkingLevel(ctx context.Context) effort.Level {
	if !s.Metadata().Capabilities.ThinkingLevels {
		return ""
	}
	if err := s.refreshThinkingMetadata(ctx); err != nil {
		return ""
	}
	return s.Metadata().ThinkingLevel
}

func (s *remoteSession) CycleThinkingLevel(ctx context.Context) (effort.Level, error) {
	if !s.Metadata().Capabilities.ThinkingLevels {
		return "", sessionUnsupported(s.ID(), SessionOperationThinkingLevel)
	}
	return s.mutateThinkingLevel(ctx, http.MethodPost, "thinking-level/cycle", nil)
}

func (s *remoteSession) SetThinkingLevel(ctx context.Context, level effort.Level) (effort.Level, error) {
	if !s.Metadata().Capabilities.ThinkingLevels {
		return "", sessionUnsupported(s.ID(), SessionOperationThinkingLevel)
	}
	return s.mutateThinkingLevel(ctx, http.MethodPatch, "thinking-level", struct {
		Level effort.Level `json:"level"`
	}{level})
}

func (s *remoteSession) refreshThinkingMetadata(ctx context.Context) error {
	if !s.Metadata().Capabilities.ThinkingLevels {
		return nil
	}
	_, err := s.mutateThinkingLevel(ctx, http.MethodGet, "thinking-level", nil)
	return err
}

func (s *remoteSession) mutateThinkingLevel(ctx context.Context, method, endpoint string, request any) (effort.Level, error) {
	var out api.SessionThinkingLevel
	if err := s.runtime.client.sessionJSON(ctx, method, s.endpoint(endpoint), request, &out); err != nil {
		return "", err
	}
	metadata := remoteSessionMetadata(out.Metadata).runtime()
	metadata.ThinkingLevels, metadata.ThinkingLevel = slices.Clone(out.Levels), out.Current
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metadata = metadata
	return out.Current, nil
}

func (s *remoteSession) Skills(ctx context.Context) ([]skills.Skill, error) {
	if !s.Metadata().Capabilities.ForkSkills {
		return nil, nil // read-only query: no skills toolset means no skills
	}
	var out []skills.Skill
	if err := s.runtime.client.sessionJSON(ctx, http.MethodGet, s.endpoint("skills"), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *remoteSession) ResolveSkillCommand(ctx context.Context, input string) (string, error) {
	if !s.Metadata().Capabilities.ForkSkills {
		return "", nil // read-only query: plain input is never an unsupported error
	}
	if !strings.HasPrefix(input, "/") {
		return "", nil
	}
	name, arg, _ := strings.Cut(strings.TrimPrefix(input, "/"), " ")
	availableSkills, err := s.Skills(ctx)
	if err != nil {
		return "", err
	}
	for _, skill := range availableSkills {
		if skill.Name == name && skill.IsFork() {
			return "", nil
		}
	}
	// Inline skill content is not exposed by the transport. Never claim
	// resolution for it; fork-mode discovery/execution remains supported.
	_ = arg
	return "", nil
}

func (s *remoteSession) StartSkillFork(ctx context.Context, operationID string, args skillstool.RunSkillArgs) error {
	if !s.Metadata().Capabilities.ForkSkills {
		return sessionUnsupported(s.ID(), SessionOperationRunSkill)
	}
	var accepted struct {
		SessionID   string `json:"session_id"`
		OperationID string `json:"operation_id"`
	}
	request := struct {
		skillstool.RunSkillArgs

		OperationID string `json:"operation_id"`
	}{RunSkillArgs: args, OperationID: operationID}
	if err := s.runtime.client.sessionJSON(ctx, http.MethodPost, s.endpoint("skills/run"), request, &accepted); err != nil {
		return err
	}
	if accepted.SessionID != s.ID() || accepted.OperationID != operationID {
		return errors.New("invalid fork-skill operation identity")
	}
	return nil
}

func (s *remoteSession) RunSkillFork(ctx context.Context, args skillstool.RunSkillArgs, _ EventSink) (*tools.ToolCallResult, error) {
	if !s.Metadata().Capabilities.ForkSkills {
		return nil, sessionUnsupported(s.ID(), SessionOperationRunSkill)
	}
	var accepted struct {
		SessionID   string `json:"session_id"`
		OperationID string `json:"operation_id"`
	}
	if err := s.runtime.client.sessionJSON(ctx, http.MethodPost, s.endpoint("skills/run"), args, &accepted); err != nil {
		return nil, err
	}
	if accepted.SessionID != s.ID() || accepted.OperationID == "" {
		return nil, errors.New("invalid fork-skill operation identity")
	}
	return tools.ResultSuccess(accepted.OperationID), nil
}

func (s *remoteSession) RefreshModelsCatalog(ctx context.Context) error {
	if !s.Metadata().Capabilities.ModelCatalogRefresh {
		return sessionUnsupported(s.ID(), SessionOperationRefreshModels)
	}
	var metadata remoteSessionMetadata
	if err := s.runtime.client.sessionJSON(ctx, http.MethodPost, s.endpoint("models/refresh"), nil, &metadata); err != nil {
		return err
	}
	s.mu.Lock()
	s.metadata = metadata.runtime()
	s.mu.Unlock()
	return s.refreshThinkingMetadata(ctx)
}

func (s *remoteSession) TogglePause(ctx context.Context) (bool, error) {
	if !s.Metadata().Capabilities.Pause {
		return false, sessionUnsupported(s.ID(), SessionOperationPause)
	}
	var out struct {
		Paused bool `json:"paused"`
	}
	if err := s.runtime.client.sessionJSON(ctx, http.MethodPost, s.endpoint("pause"), nil, &out); err != nil {
		return false, err
	}
	return out.Paused, nil
}

func (s *remoteSession) ContextBreakdown(ctx context.Context) (*ContextBreakdown, error) {
	if !s.Metadata().Capabilities.ContextInspection {
		return nil, sessionUnsupported(s.ID(), SessionOperationContext)
	}
	var out ContextBreakdown
	return &out, s.runtime.client.sessionJSON(ctx, http.MethodGet, s.endpoint("context"), nil, &out)
}

func (s *remoteSession) LiveSessions(ctx context.Context) ([]LiveSession, error) {
	if !s.Metadata().Capabilities.LiveSessions {
		return nil, sessionUnsupported(s.ID(), SessionOperationLiveSessions)
	}
	var out []LiveSession
	err := s.runtime.client.sessionJSON(ctx, http.MethodGet, s.endpoint("live-sessions"), nil, &out)
	return out, err
}

func (s *remoteSession) SetStarred(ctx context.Context, starred bool) error {
	if !s.Metadata().Capabilities.SessionEditing {
		return sessionUnsupported(s.ID(), SessionOperationSetStarred)
	}
	return s.runtime.client.sessionJSON(ctx, http.MethodPatch, s.endpoint("starred"), struct {
		Starred bool `json:"starred"`
	}{starred}, nil)
}

func (s *remoteSession) RemoveAttachment(ctx context.Context, attachmentPath string) error {
	if !s.Metadata().Capabilities.SessionEditing {
		return sessionUnsupported(s.ID(), SessionOperationRemoveAttachment)
	}
	return s.runtime.client.sessionJSON(ctx, http.MethodDelete, s.endpoint("attachments"), struct {
		Path string `json:"path"`
	}{attachmentPath}, nil)
}

func (s *remoteSession) SetTodoStatus(ctx context.Context, id, status string) ([]session.Todo, error) {
	if !s.Metadata().Capabilities.TodoEditing {
		return nil, sessionUnsupported(s.ID(), SessionOperationSetTodoStatus)
	}
	return s.editTodo(ctx, id, api.SessionTodoPatch{Status: &status})
}

func (s *remoteSession) RemoveTodo(ctx context.Context, id string) ([]session.Todo, error) {
	if !s.Metadata().Capabilities.TodoEditing {
		return nil, sessionUnsupported(s.ID(), SessionOperationRemoveTodo)
	}
	var out []session.Todo
	err := s.runtime.client.sessionJSON(ctx, http.MethodDelete, s.endpoint("todos/"+url.PathEscape(id)), nil, &out)
	return out, err
}

func (s *remoteSession) Todos(ctx context.Context) ([]session.Todo, error) {
	if !s.Metadata().Capabilities.Todos {
		return nil, sessionUnsupported(s.ID(), SessionOperationTodos)
	}
	var out []session.Todo
	if err := s.runtime.client.sessionJSON(ctx, http.MethodGet, s.endpoint("todos"), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *remoteSession) BackgroundProcessOutput(ctx context.Context, processID string, maxBytes int) (tools.BackgroundProcessOutput, error) {
	var output tools.BackgroundProcessOutput
	if processID == "" || maxBytes < 0 {
		return output, &SessionError{Kind: SessionErrorInvalid, SessionID: s.ID()}
	}
	timeout := s.runtime.client.httpClient.Timeout
	if timeout <= 0 {
		timeout = defaultSessionRequestTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	endpoint := s.endpoint("background-processes/"+url.PathEscape(processID)+"/output") + "?max_bytes=" + strconv.Itoa(maxBytes)
	err := s.runtime.client.sessionJSONWithClientFeature(ctx, s.runtime.client.httpClient, http.MethodGet, endpoint, nil, &output, api.SessionFeatureBackgroundProcessOutput)
	if transportErr, ok := errors.AsType[*sessionHTTPError](err); ok && (transportErr.status == http.StatusNotFound || transportErr.status == http.StatusNotImplemented) {
		return tools.BackgroundProcessOutput{}, tools.ErrBackgroundProcessOutputUnsupported
	}
	if err != nil {
		return tools.BackgroundProcessOutput{}, err
	}
	if output.SessionID != s.ID() || output.ProcessID != processID || output.Offset < 0 || output.Total != output.Offset+int64(len(output.Output)) {
		return tools.BackgroundProcessOutput{}, errors.New("invalid background process output identity or offsets")
	}
	return output, nil
}

func (s *remoteSession) endpoint(operation string) string {
	return api.SessionAPIPath + "/" + url.PathEscape(s.ID()) + "/" + operation
}

type remoteSessionMetadata api.SessionMetadata

func (m remoteSessionMetadata) runtime() SessionMetadata {
	capabilities := m.Capabilities
	return SessionMetadata{SessionID: m.SessionID, AgentName: m.AgentName, Historical: m.Historical, ExecutionAvailable: m.ExecutionAvailable, HistoryReason: m.HistoryReason, Model: m.Model, ThinkingLevels: slices.Clone(m.ThinkingLevels), ThinkingLevel: m.ThinkingLevel, Capabilities: SessionCapabilities{
		Historical:            capabilities.Historical,
		ExecutionAvailable:    capabilities.ExecutionAvailable,
		PendingMessageRemoval: capabilities.PendingMessageRemoval,
		Snapshots:             capabilities.Snapshots,
		ToolInspection:        capabilities.ToolInspection, ToolsetRestart: capabilities.ToolsetRestart, PermissionsInspection: capabilities.PermissionsInspection, MCPPrompts: capabilities.MCPPrompts, TodoEditing: capabilities.TodoEditing, Branching: capabilities.Branching,
		AvailableModels: slices.Clone(capabilities.AvailableModels), Durability: subagent.Durability(capabilities.Durability),
		Compaction: capabilities.Compaction, TargetCompaction: capabilities.TargetCompaction, ModelSwitching: capabilities.ModelSwitching,
		DelegationPolicy: capabilities.DelegationPolicy, StopSubtree: capabilities.StopSubtree, ContextInspection: capabilities.ContextInspection, LiveSessions: capabilities.LiveSessions, SessionEditing: capabilities.SessionEditing,
		ForkSkills: capabilities.ForkSkills, Pause: capabilities.Pause, ModelCatalogRefresh: capabilities.ModelCatalogRefresh, ThinkingLevels: capabilities.ThinkingLevels,
		Todos: capabilities.Todos,
	}}
}

type (
	remoteSessionSnapshot      = api.SessionSnapshot[SessionState, InteractionKind, json.RawMessage]
	remoteSessionEnvelope      = api.SessionEnvelope[json.RawMessage]
	remoteSessionStreamMessage = api.SessionStreamMessage[SessionState, InteractionKind, json.RawMessage]
)

func (c *Client) sessionJSON(ctx context.Context, method, endpoint string, body, result any) error {
	// Even an injected client with no global timeout retains bounded CRUD.
	timeout := c.httpClient.Timeout
	if timeout <= 0 {
		timeout = defaultSessionRequestTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return c.sessionJSONWithClient(ctx, c.httpClient, method, endpoint, body, result)
}

func (c *Client) sessionJSONWithClient(ctx context.Context, client *http.Client, method, endpoint string, body, result any) error {
	return c.sessionJSONWithClientFeature(ctx, client, method, endpoint, body, result, "")
}

func (c *Client) sessionJSONWithClientFeature(ctx context.Context, client *http.Client, method, endpoint string, body, result any, feature string) (retErr error) {
	var data []byte
	var err error
	if body != nil {
		data, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	u := *c.baseURL
	endpointPath, query, hasQuery := strings.Cut(endpoint, "?")
	u.Path = path.Join(u.Path, endpointPath)
	if hasQuery {
		u.RawQuery = query
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(data))
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set(api.SessionFeaturesHeader, api.SessionFeatureBackgroundProcesses+","+api.SessionFeatureBackgroundProcessOutput)
	if c.authToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.authToken)
	}
	var received responseByteCounter
	phase := sessionRequestPhase(method, endpointPath, query)
	debug := phase != "" && slog.Default().Enabled(ctx, slog.LevelDebug)
	var started time.Time
	var headers time.Duration
	var status int
	if debug {
		started = time.Now()
		defer func() {
			slog.DebugContext(ctx, "Session transport timing", "phase", phase, "elapsed", time.Since(started), "headers_elapsed", headers,
				"response_bytes", received.bytes, "status", status, "ok", retErr == nil)
		}()
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("session request: %w", err)
	}
	defer resp.Body.Close()
	reader := io.Reader(resp.Body)
	if debug {
		headers, status = time.Since(started), resp.StatusCode
		received.Reader = resp.Body
		reader = &received
	}
	return decodeSessionResponse(resp, reader, result, feature)
}

func decodeSessionResponse(resp *http.Response, reader io.Reader, result any, feature string) error {
	if resp.StatusCode >= 400 {
		return decodeSessionHTTPError(resp.StatusCode, reader)
	}
	if feature != "" && !slices.ContainsFunc(strings.Split(resp.Header.Get(api.SessionFeaturesHeader), ","), func(token string) bool { return strings.TrimSpace(token) == feature }) {
		return tools.ErrBackgroundProcessOutputUnsupported
	}
	if result == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	dec := json.NewDecoder(reader)
	// Responses are versioned by required identities; tolerate additive fields
	// so newer servers remain usable by older clients.
	if err := dec.Decode(result); err != nil {
		return fmt.Errorf("decode session response: %w", err)
	}
	return nil
}

func sessionRequestPhase(method, endpoint, query string) string {
	switch {
	case method == http.MethodGet && (query == "view=prepare-info" || query == "view=prepare-info&projection="+api.SessionViewMetadataProjection):
		return "prepare_view"
	case method == http.MethodPatch && (query == "view=open-view" || query == "view=open-view&projection="+api.SessionViewMetadataProjection):
		return "open_view"
	case method == http.MethodGet && strings.HasSuffix(endpoint, "/history"):
		return "older_history"
	case method == http.MethodGet && strings.HasSuffix(endpoint, "/history/item"):
		return "history_item"
	case method == http.MethodGet && strings.HasSuffix(endpoint, "/snapshot"):
		return "snapshot"
	case method == http.MethodPost && endpoint == api.SessionAPIPath:
		return "create_session"
	}
	return ""
}

type responseByteCounter struct {
	io.Reader
	bytes int64
}

func (r *responseByteCounter) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.bytes += int64(n)
	return n, err
}

func decodeSessionHTTPError(status int, reader io.Reader) error {
	body, _ := io.ReadAll(io.LimitReader(reader, 64<<10))
	var payload struct {
		Message   any                `json:"message"`
		Error     string             `json:"error"`
		Operation string             `json:"operation"`
		Reason    SessionErrorReason `json:"reason"`
		SessionID string             `json:"session_id"`
		Detail    string             `json:"detail,omitempty"`
	}
	_ = json.Unmarshal(body, &payload)
	if payload.Error == "history_cursor_stale" {
		return ErrHistoryCursorStale
	}
	if payload.Error == "background_process_not_found" {
		return tools.ErrBackgroundProcessNotFound
	}
	if payload.Error == "background_process_output_unsupported" {
		return tools.ErrBackgroundProcessOutputUnsupported
	}
	kind := SessionErrorInvalid
	validKind := func(candidate SessionErrorKind) bool {
		switch candidate {
		case SessionErrorPersistence, SessionErrorConflict, SessionErrorInterrupted, SessionErrorInvalid, SessionErrorNotFound, SessionErrorCapacity, SessionErrorStopped, SessionErrorClosed, SessionErrorStale, SessionErrorUnsupported, SessionErrorWrongSession, SessionErrorHistorical:
			return true
		default:
			return false
		}
	}
	if candidate := SessionErrorKind(payload.Error); validKind(candidate) {
		kind = candidate
	} else {
		switch status {
		case http.StatusServiceUnavailable:
			kind = SessionErrorPersistence
		case http.StatusNotFound:
			kind = SessionErrorNotFound
		case http.StatusTooManyRequests:
			kind = SessionErrorCapacity
		case http.StatusPreconditionFailed:
			kind = SessionErrorStale
		case http.StatusNotImplemented:
			kind = SessionErrorUnsupported
		case http.StatusConflict:
			kind = SessionErrorStopped
		}
	}
	return &sessionHTTPError{status: status, err: &SessionError{Kind: kind, SessionID: payload.SessionID, Operation: SessionOperation(payload.Operation), Reason: payload.Reason, Detail: payload.Detail}}
}

func (c *Client) attachSession(ctx context.Context, id string, options ObserveOptions) (Observation, error) {
	projection := ""
	if options.HistoryTail != nil {
		projection = api.SessionHistoryProjection
	}
	return c.attachSessionProjection(ctx, id, options, projection)
}

func (c *Client) attachSessionProjection(ctx context.Context, id string, options ObserveOptions, projection string) (_ Observation, retErr error) {
	started := time.Now()
	var received responseByteCounter
	var headers time.Duration
	var status int
	var baselineBytes int64
	debug := slog.Default().Enabled(ctx, slog.LevelDebug)
	if debug {
		defer func() {
			if retErr != nil {
				baselineBytes = received.bytes
			}
			slog.DebugContext(ctx, "Session transport timing", "phase", "observe_baseline", "elapsed", time.Since(started), "headers_elapsed", headers,
				"response_bytes", baselineBytes, "status", status, "tree", options.Tree, "resumed", options.Since != nil, "ok", retErr == nil)
		}()
	}
	u := *c.baseURL
	u.Path = path.Join(u.Path, api.SessionAPIPath+"/"+url.PathEscape(id)+"/events")
	if options.HistoryTail != nil {
		if options.Tree || options.Since != nil {
			return Observation{}, &SessionError{Kind: SessionErrorInvalid, SessionID: id, Operation: SessionOperationObserve}
		}
		q, err := historyQuery(*options.HistoryTail)
		if err != nil {
			return Observation{}, err
		}
		u.RawQuery = q.Encode()
	} else if projection != "" {
		q := u.Query()
		q.Set("projection", projection)
		u.RawQuery = q.Encode()
	}
	if options.Tree {
		q := u.Query()
		q.Set("tree", "true")
		if options.TreeInteractions {
			q.Set("tree_interactions", "true")
		}
		u.RawQuery = q.Encode()
	}
	if options.Since != nil {
		q := u.Query()
		q.Set("since", strconv.FormatUint(*options.Since, 10))
		if options.SinceEpoch != "" {
			q.Set("since_epoch", options.SinceEpoch)
		}
		u.RawQuery = q.Encode()
	}
	observerID := rand.Text()
	initialInterest, err := json.Marshal(options.BackgroundOutputInterest)
	count := 0
	for sessionID, processes := range options.BackgroundOutputInterest {
		if sessionID == "" {
			return Observation{}, &SessionError{Kind: SessionErrorInvalid, SessionID: id}
		}
		count += len(processes)
		for _, processID := range processes {
			if processID == "" {
				return Observation{}, &SessionError{Kind: SessionErrorInvalid, SessionID: id}
			}
		}
	}
	if err != nil || len(initialInterest) > api.SessionBackgroundOutputInterestMaxBytes || count > api.SessionBackgroundOutputInterestMaxProcesses {
		return Observation{}, &SessionError{Kind: SessionErrorInvalid, SessionID: id}
	}
	streamCtx, cancelStream := context.WithCancel(ctx)
	watchdog := newSessionStreamWatchdog(cancelStream, defaultSessionRequestTimeout, sessionStreamIdleTimeout)
	cancel := func() { watchdog.stop(); cancelStream() }
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, u.String(), http.NoBody)
	if err != nil {
		cancel()
		return Observation{}, err
	}
	if options.Since != nil {
		req.Header.Set("Last-Event-ID", strconv.FormatUint(*options.Since, 10))
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set(api.SessionObserverHeader, observerID)
	req.Header.Set(api.SessionBackgroundOutputInterestHeader, string(initialInterest))
	req.Header.Set(api.SessionFeaturesHeader, api.SessionFeatureBackgroundProcesses+","+api.SessionFeatureBackgroundProcessOutput)
	if c.authToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.authToken)
	}
	resp, err := c.longLivedHTTPClient().Do(req) //nolint:bodyclose // ownership transfers to the observation goroutine on success
	if err != nil {
		cancel()
		return Observation{}, err
	}
	headers, status = time.Since(started), resp.StatusCode
	reader := io.Reader(resp.Body)
	if debug {
		received.Reader = resp.Body
		reader = &received
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		err := decodeSessionHTTPError(resp.StatusCode, reader)
		cancel()
		return Observation{}, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		cancel()
		return Observation{}, protocolError(fmt.Errorf("unexpected session stream HTTP status %d", resp.StatusCode))
	}
	supportsOutputInterest := slices.ContainsFunc(strings.Split(resp.Header.Get(api.SessionFeaturesHeader), ","), func(token string) bool { return strings.TrimSpace(token) == api.SessionFeatureBackgroundProcessOutput })
	scanner := bufio.NewScanner(sessionStreamReader{Reader: reader, watchdog: watchdog})
	scanner.Split(scanSessionLines)
	scanner.Buffer(make([]byte, 0, 64<<10), maxSSELineBytes)
	first, err := scanSessionMessage(scanner)
	if err != nil {
		resp.Body.Close()
		cancel()
		return Observation{}, sessionStreamReadError(err)
	}
	if first.Version != sessionWireVersion || first.Type != "snapshot" || first.Snapshot == nil {
		resp.Body.Close()
		cancel()
		return Observation{}, protocolError(errors.New("session stream did not begin with a versioned snapshot"))
	}
	snapshot, err := c.decodeSessionSnapshot(*first.Snapshot)
	if err == nil && snapshot.Status.SessionID != id {
		err = fmt.Errorf("observation identity differs from requested session %q", id)
	}
	if err != nil {
		resp.Body.Close()
		cancel()
		return Observation{}, protocolError(err)
	}
	if projection != "" && snapshot.Projection != projection {
		if snapshot.Projection != "" {
			resp.Body.Close()
			cancel()
			return Observation{}, protocolError(errors.New("unexpected session observation projection"))
		}
		// An older peer may ignore the query and already provide the full baseline.
		projection = ""
	}
	snapshots := []SessionSnapshot{snapshot}
	witnessParents := map[string]string{}
	if options.Tree && snapshot.Session.SubagentTree != nil {
		root, found := subtreeForSession(*snapshot.Session.SubagentTree, id)
		if !found {
			resp.Body.Close()
			cancel()
			return Observation{}, protocolError(errors.New("tree snapshot does not contain requested root"))
		}
		var witnessErr error
		var collect func(subagent.NodeSnapshot, string)
		collect = func(node subagent.NodeSnapshot, parent string) {
			member := node.Node.SessionID
			if rootID, ok := nodeRootSessionID(node.Node.ID); ok {
				if member != "" && member != rootID {
					witnessErr = errors.New("inconsistent tree root identity")
				}
				member = rootID
			}
			if member != "" {
				if _, duplicate := witnessParents[member]; duplicate {
					witnessErr = errors.New("duplicate tree witness session")
				}
				witnessParents[member] = parent
				parent = member
			}
			for _, child := range node.Children {
				collect(child, parent)
			}
		}
		collect(root, "")
		if _, containsRoot := witnessParents[id]; !containsRoot || witnessParents[id] != "" {
			witnessErr = errors.New("invalid tree witness root")
		}
		if witnessErr != nil {
			resp.Body.Close()
			cancel()
			return Observation{}, protocolError(witnessErr)
		}
	}
	var replay []SessionEvent
	replayBytes := 0
	replaySequences := map[string]uint64{}
	for _, item := range snapshots {
		replaySequences[item.Status.SessionID] = item.Cursor
	}
	baseline := options.Since == nil || options.SinceEpoch != snapshot.Epoch
	replayEpochs := map[string]string{id: snapshot.Epoch}
	if !baseline {
		replaySequences[id] = *options.Since
	}
	for {
		message, scanErr := scanSessionMessage(scanner)
		if scanErr != nil {
			resp.Body.Close()
			cancel()
			return Observation{}, sessionStreamReadError(scanErr)
		}
		if message.Version != sessionWireVersion {
			resp.Body.Close()
			cancel()
			return Observation{}, protocolError(fmt.Errorf("unsupported session wire version %d", message.Version))
		}
		if options.Tree && message.Type == "snapshot" && message.Snapshot != nil {
			additional, decodeErr := c.decodeSessionSnapshot(*message.Snapshot)
			if decodeErr == nil {
				if additional.Projection != projection {
					decodeErr = errors.New("inconsistent tree snapshot projection")
				}
				_, duplicate := replaySequences[additional.Status.SessionID]
				witnessParent, witnessed := witnessParents[additional.Session.ID]
				if additional.Session.ParentID == "" {
					additional.Session.ParentID = witnessParent
				}
				if duplicate || (witnessed && additional.Session.ParentID != witnessParent) {
					decodeErr = errors.New("invalid tree session membership")
				}
			}
			if decodeErr != nil {
				resp.Body.Close()
				cancel()
				return Observation{}, protocolError(decodeErr)
			}
			snapshots = append(snapshots, additional)
			replaySequences[additional.Status.SessionID] = additional.Cursor
			replayEpochs[additional.Status.SessionID] = additional.Epoch
			continue
		}
		if message.Type == "ready" {
			if options.Tree {
				parents := make(map[string]string, len(snapshots))
				for _, item := range snapshots {
					parents[item.Session.ID] = item.Session.ParentID
				}
				for _, item := range snapshots[1:] {
					seen := map[string]bool{}
					for current := item.Session.ID; current != id; current = parents[current] {
						if current == "" || seen[current] {
							resp.Body.Close()
							cancel()
							return Observation{}, protocolError(errors.New("invalid tree session membership"))
						}
						seen[current] = true
					}
				}
			}
			if !options.Tree && message.Cursor != snapshot.Cursor {
				resp.Body.Close()
				cancel()
				return Observation{}, protocolError(errors.New("session ready cursor does not match snapshot"))
			}
			break
		}
		if message.Type != "event" || message.Envelope == nil {
			resp.Body.Close()
			cancel()
			return Observation{}, protocolError(fmt.Errorf("unexpected session stream message %q", message.Type))
		}
		envelope, decodeErr := c.decodeSessionEnvelope(*message.Envelope)
		if decodeErr != nil {
			resp.Body.Close()
			cancel()
			return Observation{}, protocolError(decodeErr)
		}
		if _, output := envelope.Event.(*BackgroundProcessOutputEvent); output {
			resp.Body.Close()
			cancel()
			return Observation{}, protocolError(errors.New("background process output cannot be replayed"))
		}
		previous, known := replaySequences[envelope.SessionID]
		_, processReplacement := envelope.Event.(*BackgroundProcessesEvent)
		zeroSeed := known && envelope.IsLiveSeed() && (baseline || processReplacement)
		if !known || envelope.Epoch != replayEpochs[envelope.SessionID] || (!options.Tree && envelope.SessionID != id) || (!envelope.Gap && !zeroSeed && envelope.Sequence == 0) || (envelope.Sequence != 0 && !envelope.Gap && envelope.Sequence != previous+1) {
			resp.Body.Close()
			cancel()
			return Observation{}, protocolError(errors.New("invalid session replay sequence or session"))
		}
		if envelope.Gap && envelope.FirstAvailable > 0 {
			replaySequences[envelope.SessionID] = envelope.FirstAvailable - 1
		} else if envelope.Sequence != 0 {
			replaySequences[envelope.SessionID] = envelope.Sequence
		}
		replayBytes += estimateEventBytes(envelope.Event) + len(envelope.TurnID) + len(envelope.InteractionID)
		if len(replay) >= maxSessionEventSubscriberBuffer || replayBytes > maxSessionEventSubscriberBytes {
			resp.Body.Close()
			cancel()
			return Observation{}, protocolError(errors.New("session replay exceeds observation limits"))
		}
		replay = append(replay, envelope)
	}
	baselineBytes = received.bytes
	watchdog.touch(true)
	var events chan SessionEvent
	if !options.Tree || !options.OrderedTree {
		events = make(chan SessionEvent)
	}
	var sessionsAdded chan SessionSnapshot
	var updates chan TreeUpdate
	if options.Tree {
		if options.OrderedTree {
			updates = make(chan TreeUpdate)
		} else {
			sessionsAdded = make(chan SessionSnapshot)
		}
	}
	errorsCh := make(chan error, 1)
	go func() {
		if events != nil {
			defer close(events)
		}
		if sessionsAdded != nil {
			defer close(sessionsAdded)
		}
		if updates != nil {
			defer close(updates)
		}
		defer close(errorsCh)
		defer resp.Body.Close()
		defer cancel()
		lastSequences := make(map[string]uint64, len(snapshots))
		for _, item := range snapshots {
			lastSequences[item.Status.SessionID] = item.Cursor
		}
		for sessionID, sequence := range replaySequences {
			lastSequences[sessionID] = max(lastSequences[sessionID], sequence)
		}
		lastSequence := snapshot.Cursor
		for _, envelope := range replay {
			if envelope.Sequence != 0 {
				lastSequence = max(lastSequence, envelope.Sequence)
			}
		}
		for {
			m, e := scanSessionMessage(scanner)
			if e != nil {
				if watchdog.timedOut() {
					errorsCh <- fmt.Errorf("session observation idle timeout: %w", context.DeadlineExceeded)
				} else if streamCtx.Err() == nil {
					errorsCh <- fmt.Errorf("session observation terminated at cursor %d: %w", lastSequence, sessionStreamReadError(e))
				}
				return
			}
			if options.Tree && m.Version == sessionWireVersion && m.Type == "snapshot" && m.Snapshot != nil {
				additional, decodeErr := c.decodeSessionSnapshot(*m.Snapshot)
				if decodeErr != nil {
					errorsCh <- protocolError(decodeErr)
					return
				}
				if additional.Projection != projection {
					errorsCh <- protocolError(errors.New("inconsistent dynamic tree snapshot projection"))
					return
				}
				if additional.Session.ParentID == "" {
					additional.Session.ParentID = witnessParents[additional.Session.ID]
				}
				_, parentKnown := lastSequences[additional.Session.ParentID]
				if _, exists := lastSequences[additional.Status.SessionID]; exists || !parentKnown {
					errorsCh <- protocolError(errors.New("invalid tree session membership"))
					return
				}
				var seeds []SessionEvent
				for _, raw := range m.Snapshot.LiveSeeds {
					seed, err := c.decodeSessionEnvelope(raw)
					if err != nil || !seed.IsLiveSeed() || seed.SessionID != additional.Status.SessionID || seed.Epoch != additional.Epoch {
						errorsCh <- protocolError(errors.New("invalid dynamic tree live seed"))
						return
					}
					seeds = append(seeds, seed)
				}
				lastSequences[additional.Status.SessionID] = additional.Cursor
				replayEpochs[additional.Status.SessionID] = additional.Epoch
				if updates != nil {
					select {
					case updates <- TreeUpdate{Snapshot: &additional, Replay: seeds}:
					case <-streamCtx.Done():
						return
					}
				} else {
					select {
					case sessionsAdded <- additional:
					case <-streamCtx.Done():
						return
					}
					for _, seed := range seeds {
						select {
						case events <- seed:
						case <-streamCtx.Done():
							return
						}
					}
				}
				continue
			}
			if m.Version != sessionWireVersion || m.Type != "event" || m.Envelope == nil {
				errorsCh <- protocolError(fmt.Errorf("invalid session observation message at cursor %d", lastSequence))
				return
			}
			env, e := c.decodeSessionEnvelope(*m.Envelope)
			if e != nil {
				errorsCh <- protocolError(fmt.Errorf("decode session observation at cursor %d: %w", lastSequence, e))
				return
			}
			previous, known := lastSequences[env.SessionID]
			_, output := env.Event.(*BackgroundProcessOutputEvent)
			if output && !supportsOutputInterest {
				continue
			}
			if !known || env.Epoch != replayEpochs[env.SessionID] || (!options.Tree && env.SessionID != id) || (!env.Gap && env.Sequence == 0 && !output) || (env.Sequence != 0 && !env.Gap && env.Sequence != previous+1) {
				errorsCh <- protocolError(fmt.Errorf("invalid session observation sequence %d after %d", env.Sequence, previous))
				return
			}
			if env.Gap && env.FirstAvailable > 0 {
				lastSequences[env.SessionID] = env.FirstAvailable - 1
			} else if env.Sequence != 0 {
				lastSequences[env.SessionID], lastSequence = env.Sequence, env.Sequence
			}
			if updates != nil {
				select {
				case updates <- TreeUpdate{Event: &env}:
				case <-streamCtx.Done():
					return
				}
				continue
			}
			select {
			case events <- env:
			case <-streamCtx.Done():
				return
			}
		}
	}()
	var setInterest func(string, []string) error
	if supportsOutputInterest {
		var interestMu sync.Mutex
		setInterest = func(sessionID string, processIDs []string) error {
			interestMu.Lock()
			defer interestMu.Unlock()
			if streamCtx.Err() != nil {
				return ErrSessionClosed
			}
			if sessionID == "" || len(processIDs) > api.SessionBackgroundOutputInterestMaxProcesses {
				return &SessionError{Kind: SessionErrorInvalid, SessionID: sessionID}
			}
			request := api.SessionBackgroundOutputInterest{ObserverID: observerID, SessionID: sessionID, ProcessIDs: processIDs}
			data, err := json.Marshal(map[string][]string{sessionID: processIDs})
			if err != nil || len(data) > api.SessionBackgroundOutputInterestMaxBytes {
				return &SessionError{Kind: SessionErrorInvalid, SessionID: sessionID}
			}
			requestCtx, cancel := context.WithTimeout(streamCtx, defaultSessionRequestTimeout)
			defer cancel()
			err = c.sessionJSONWithClientFeature(requestCtx, c.httpClient, http.MethodPut, api.SessionAPIPath+"/"+url.PathEscape(id)+"/background-output-interest", request, nil, api.SessionFeatureBackgroundProcessOutput)
			if transportErr, ok := errors.AsType[*sessionHTTPError](err); ok && transportErr.status == http.StatusNotImplemented {
				return tools.ErrBackgroundProcessOutputUnsupported
			}
			return err
		}
	} else {
		setInterest = func(string, []string) error { return tools.ErrBackgroundProcessOutputUnsupported }
	}
	var once sync.Once
	return Observation{SetBackgroundOutputInterest: setInterest, Initial: snapshots, TreeUpdates: updates, SessionsAdded: sessionsAdded, Replay: replay, Events: events, Errors: errorsCh, Cancel: func() { once.Do(cancel) }}, nil
}

const remoteSnapshotChunkBytes = 64 << 10

func scanSessionMessage(scanner *bufio.Scanner) (remoteSessionStreamMessage, error) {
	message, err := scanSessionFrame(scanner)
	if err != nil || message.Type != "snapshot_begin" {
		return message, err
	}
	if message.Version != sessionWireVersion {
		return message, errors.New("unsupported snapshot wire version")
	}
	reader := &snapshotChunkReader{scanner: scanner, cursor: message.Cursor}
	decoder := json.NewDecoder(reader)
	var snapshot remoteSessionSnapshot
	if err := decoder.Decode(&snapshot); err != nil {
		return message, fmt.Errorf("decode chunked snapshot: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err != nil {
			return message, fmt.Errorf("decode chunked snapshot ending: %w", err)
		}
		return message, errors.New("chunked snapshot has invalid ending")
	}
	if snapshot.Cursor != message.Cursor {
		return message, errors.New("chunked snapshot cursor mismatch")
	}
	return remoteSessionStreamMessage{Version: message.Version, Type: "snapshot", Snapshot: &snapshot}, nil
}

type snapshotChunkReader struct {
	scanner *bufio.Scanner
	cursor  uint64
	pending []byte
	done    bool
}

func (r *snapshotChunkReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(r.pending) == 0 && !r.done {
		message, err := scanSessionFrame(r.scanner)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return 0, err
		}
		if message.Version != sessionWireVersion || message.Cursor != r.cursor {
			return 0, errors.New("invalid snapshot chunk boundary")
		}
		switch message.Type {
		case "snapshot_chunk":
			if len(message.Chunk) == 0 || len(message.Chunk) > remoteSnapshotChunkBytes {
				return 0, errors.New("invalid snapshot chunk size")
			}
			r.pending = message.Chunk
		case "snapshot_end":
			r.done = true
		default:
			return 0, errors.New("unexpected snapshot chunk frame")
		}
	}
	if r.done {
		return 0, io.EOF
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

func scanSessionFrame(scanner *bufio.Scanner) (remoteSessionStreamMessage, error) {
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 || line[0] == ':' {
			continue
		}
		data, ok := bytes.CutPrefix(line, []byte("data: "))
		if !ok {
			continue
		}
		var head struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(data, &head); err != nil {
			return remoteSessionStreamMessage{}, err
		}
		if head.Type == "snapshot_chunk" && len(data) > 2*remoteSnapshotChunkBytes {
			return remoteSessionStreamMessage{}, errors.New("snapshot chunk frame exceeds limit")
		}
		var m remoteSessionStreamMessage
		// SSE envelopes retain strict identity/version checks below while allowing
		// additive fields in envelopes and event payloads.
		if err := json.Unmarshal(data, &m); err != nil {
			return m, err
		}
		if m.Version != sessionWireVersion {
			return m, fmt.Errorf("unsupported session wire version %d (expected %d)", m.Version, sessionWireVersion)
		}
		return m, nil
	}
	if err := scanner.Err(); err != nil {
		return remoteSessionStreamMessage{}, err
	}
	return remoteSessionStreamMessage{}, io.EOF
}

func (c *Client) decodeSessionSnapshot(in remoteSessionSnapshot) (SessionSnapshot, error) {
	if in.Session == nil || in.Session.ID == "" || in.Status.SessionID != in.Session.ID {
		return SessionSnapshot{}, errors.New("invalid session snapshot identity")
	}
	in.Session.ParentID = in.ParentSessionID
	out := SessionSnapshot{Projection: in.Projection, BackgroundProcesses: in.BackgroundProcesses, Session: in.Session, Status: SessionStatus(in.Status), Cursor: in.Cursor, Epoch: in.Epoch, TranscriptPosition: in.TranscriptPosition, TitleStatus: in.TitleStatus}
	switch in.Projection {
	case api.SessionHistoryProjection:
		if err := decodeHistoryPage(&out, in.History, in.Items); err != nil {
			return SessionSnapshot{}, err
		}
		width := out.History.BeforePosition - out.History.StartPosition
		if width > maxHistoryItems || width != out.History.ScannedPositions || out.History.BeforePosition != out.TranscriptPosition || out.Session.ItemCount() != 0 {
			return SessionSnapshot{}, errors.New("invalid initial history page")
		}
	case api.SessionViewMetadataProjection:
		if out.Session.ItemCount() != 0 || in.History != nil || len(in.Items) != 0 {
			return SessionSnapshot{}, errors.New("invalid metadata-only observation")
		}
	}
	seenProcesses := make(map[string]struct{}, len(out.BackgroundProcesses))
	for _, process := range out.BackgroundProcesses {
		if process.SessionID != in.Session.ID || !validBackgroundProcess(process) {
			return SessionSnapshot{}, errors.New("invalid background process snapshot identity")
		}
		if _, duplicate := seenProcesses[process.ID]; duplicate {
			return SessionSnapshot{}, errors.New("duplicate background process snapshot identity")
		}
		seenProcesses[process.ID] = struct{}{}
	}
	for _, raw := range in.Presentation {
		event, err := c.decodeSessionEvent(raw)
		if err != nil {
			return out, err
		}
		out.Presentation = append(out.Presentation, event)
	}
	for _, pending := range in.PendingInputs {
		out.PendingInputs = append(out.PendingInputs, PendingInput{TurnID: pending.TurnID, Content: pending.Content, MultiContent: pending.MultiContent, SessionPosition: pending.SessionPosition, InputOrigin: pending.InputOrigin, SenderID: pending.SenderID, SenderName: pending.SenderName, ReportOutcome: pending.ReportOutcome, InputMode: pending.InputMode})
	}
	for _, v := range in.Interactions {
		if v.SessionID != in.Session.ID || v.InteractionID == "" {
			return out, errors.New("invalid session interaction identity")
		}
		e, err := c.decodeSessionEvent(v.Event)
		if err != nil {
			return out, err
		}
		if scoped, ok := e.(SessionScoped); ok && scoped.GetSessionID() != "" && scoped.GetSessionID() != v.SessionID {
			return out, errors.New("snapshot event session identity mismatch")
		}
		if token := interactionEventID(e); token != "" && token != v.InteractionID {
			return out, errors.New("snapshot interaction token mismatch")
		}
		out.Interactions = append(out.Interactions, InteractionSnapshot{SessionID: v.SessionID, InteractionID: v.InteractionID, ElicitationID: v.ElicitationID, Kind: v.Kind, Event: e})
	}
	return out, nil
}

func (c *Client) decodeSessionEnvelope(in remoteSessionEnvelope) (SessionEvent, error) {
	if in.Version != sessionWireVersion || in.SessionID == "" || (in.Sequence == 0 && !in.Gap && len(in.Event) == 0) {
		return SessionEvent{}, errors.New("invalid session envelope identity or version")
	}
	out := SessionEvent{Version: in.Version, SessionID: in.SessionID, TurnID: in.TurnID, InteractionID: in.InteractionID, Sequence: in.Sequence, Epoch: in.Epoch, TranscriptPosition: in.TranscriptPosition, Gap: in.Gap, FirstAvailable: in.FirstAvailable}
	if len(in.Event) > 0 {
		e, err := c.decodeSessionEvent(in.Event)
		if err != nil {
			return out, err
		}
		if scoped, ok := e.(SessionScoped); ok && scoped.GetSessionID() != "" && scoped.GetSessionID() != in.SessionID {
			return out, errors.New("event session identity mismatch")
		}
		switch e.(type) {
		case *ToolCallConfirmationEvent, *MaxIterationsReachedEvent, *ElicitationRequestEvent, *InteractionResolvedEvent:
			if in.InteractionID == "" || (interactionEventID(e) != "" && interactionEventID(e) != in.InteractionID) {
				return out, errors.New("interaction event identity mismatch")
			}
		}
		if resolved, ok := e.(*InteractionResolvedEvent); ok {
			if resolved.SessionID != in.SessionID || resolved.InteractionID != in.InteractionID {
				return out, errors.New("interaction resolution identity mismatch")
			}
			switch string(resolved.Reason) {
			case "responded", "canceled", "stopped":
			default:
				return out, errors.New("invalid interaction resolution reason")
			}
		}
		if _, output := e.(*BackgroundProcessOutputEvent); output && (in.Sequence != 0 || in.Gap || in.FirstAvailable != 0 || in.TranscriptPosition != -1 || in.TurnID != "" || in.InteractionID != "") {
			return out, errors.New("invalid live background process output envelope")
		}
		out.Event = e
	}
	return out, nil
}

func validBackgroundProcess(process tools.BackgroundProcess) bool {
	if process.ID == "" || process.StartedAt.IsZero() {
		return false
	}
	switch process.State {
	case tools.BackgroundProcessRunning:
		return process.FinishedAt.IsZero()
	case tools.BackgroundProcessCompleted, tools.BackgroundProcessStopped, tools.BackgroundProcessFailed:
		return !process.FinishedAt.IsZero()
	default:
		return false
	}
}

func (c *Client) decodeSessionEvent(raw json.RawMessage) (Event, error) {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return nil, err
	}
	factory, ok := c.registry[head.Type]
	if !ok {
		return nil, fmt.Errorf("unknown session event type %q", head.Type)
	}
	event := factory()
	if err := json.Unmarshal(raw, event); err != nil {
		return nil, err
	}
	if output, ok := event.(*BackgroundProcessOutputEvent); ok {
		if output.SessionID == "" || output.ProcessID == "" || output.ToolCallID == "" || output.Offset < 0 {
			return nil, errors.New("invalid background process output event")
		}
	}
	if processes, ok := event.(*BackgroundProcessesEvent); ok {
		if processes.SessionID == "" {
			return nil, errors.New("invalid background process event identity")
		}
		seen := make(map[string]struct{}, len(processes.Processes))
		for _, process := range processes.Processes {
			if process.SessionID != processes.SessionID || !validBackgroundProcess(process) {
				return nil, errors.New("invalid background process event identity")
			}
			if _, duplicate := seen[process.ID]; duplicate {
				return nil, errors.New("duplicate background process event identity")
			}
			seen[process.ID] = struct{}{}
		}
	}
	return event, nil
}

var (
	_ SessionRuntime                      = (*SessionTransport)(nil)
	_ SessionViewInfoReader               = (*SessionTransport)(nil)
	_ SessionViewPreparer                 = (*SessionTransport)(nil)
	_ SessionHandle                       = (*remoteSession)(nil)
	_ tools.BackgroundProcessOutputSource = (*remoteSession)(nil)
)

func (s *remoteSession) AwaitTurn(ctx context.Context, turnID string) error {
	return s.runtime.client.sessionWaitJSON(ctx, http.MethodPost, s.endpoint("turns/"+url.PathEscape(turnID)+"/wait"), nil, nil)
}

func (s *remoteSession) AwaitWorkflow(ctx context.Context) (WorkflowSettlement, error) {
	var settlement WorkflowSettlement
	err := s.runtime.client.sessionWaitJSON(ctx, http.MethodPost, s.endpoint("workflow/wait"), nil, &settlement)
	return settlement, err
}

// ConfirmedSessionViewInfo reads the server's confirmed identity without
// reserving, publishing, or starting a session owner.
func (r *SessionTransport) ConfirmedSessionViewInfo(ctx context.Context, id string) (PreparedSessionViewInfo, error) {
	return r.confirmedSessionViewInfo(ctx, id, "")
}

func (r *SessionTransport) confirmedSessionViewInfo(ctx context.Context, id, projection string) (PreparedSessionViewInfo, error) {
	var response struct {
		Version    int                     `json:"version"`
		View       string                  `json:"view"`
		Projection string                  `json:"projection"`
		Info       PreparedSessionViewInfo `json:"info"`
	}
	endpoint := api.SessionAPIPath + "/" + url.PathEscape(id) + "?view=prepare-info"
	if projection != "" {
		endpoint += "&projection=" + projection
	}
	if err := r.client.sessionJSON(ctx, http.MethodGet, endpoint, nil, &response); err != nil {
		return PreparedSessionViewInfo{}, err
	}
	if response.Version != sessionWireVersion || response.View != "prepare-info" || response.Projection != projection {
		return PreparedSessionViewInfo{}, UnsupportedSessionOperation(id, "prepare_view")
	}
	if projection == api.SessionViewMetadataProjection && response.Info.Attach != nil && response.Info.Session != nil {
		// Metadata carries one session header for both representations of the child.
		response.Info.Attach.Session = response.Info.Session.Clone()
	}
	return r.validateSessionViewInfo(id, response.Info)
}

func (r *SessionTransport) validateSessionViewInfo(id string, info PreparedSessionViewInfo) (PreparedSessionViewInfo, error) {
	if info.SessionID != id || info.Session == nil || info.Session.ID != id || info.Binding.AgentName == "" || info.WorkingDir != info.Session.WorkingDir || info.RootSessionID == "" {
		return PreparedSessionViewInfo{}, errors.New("invalid prepared session view identity")
	}
	if info.RootBinding.AgentName != "" && (info.RootBinding.ParentSessionID != "" || info.RootSessionID == id && (info.RootWorkingDir != info.WorkingDir || info.RootBinding.AgentName != info.Binding.AgentName)) {
		return PreparedSessionViewInfo{}, errors.New("invalid prepared root owner identity")
	}
	if r.source != "" && info.Session.AttributesSnapshot()["docker-agent.actor.source"] != r.source {
		return PreparedSessionViewInfo{}, &SessionError{Kind: SessionErrorWrongSession, SessionID: id, Operation: "prepare_view", Detail: "session belongs to a different source"}
	}
	// Session JSON omits execution identity; confirmed metadata carries it.
	info.Session.ParentID = info.Binding.ParentSessionID
	info.Session.AgentName = info.ActiveAgentName
	if info.Session.AgentName == "" {
		info.Session.AgentName = info.Binding.AgentName
		if info.Attach != nil {
			info.Session.AgentName = info.Attach.Agent
		}
	}
	info.ActiveAgentName = info.Session.AgentName
	if info.Session.ParentID == "" {
		if info.RootSessionID != id || info.Attach != nil {
			return PreparedSessionViewInfo{}, errors.New("invalid prepared root view identity")
		}
	} else if info.RootSessionID == id || info.Attach == nil || info.Attach.NodeID == "" || info.Attach.Session == nil || info.Attach.Session.ID != id || info.Attach.ParentSessionID != info.Session.ParentID || info.Attach.Agent != info.Session.AgentName {
		return PreparedSessionViewInfo{}, errors.New("invalid prepared child view identity")
	}
	if info.Attach != nil {
		info.Attach.Session.ParentID = info.Binding.ParentSessionID
		info.Attach.Session.AgentName = info.ActiveAgentName
	}
	return cloneSessionViewInfo(info), nil
}

// PrepareSessionView holds only confirmed information on the client. The server
// owns no reservation across HTTP requests; Commit revalidates and publishes in
// one authenticated open_view request.
func (r *SessionTransport) PrepareSessionView(ctx context.Context, id string) (PreparedSessionView, error) {
	return r.prepareSessionView(ctx, id, "")
}

// PrepareSessionViewMetadata confirms identity without transferring transcript
// data during preparation. Opted-in selected views commit with metadata as well.
func (r *SessionTransport) PrepareSessionViewMetadata(ctx context.Context, id string) (PreparedSessionView, error) {
	return r.prepareSessionView(ctx, id, api.SessionViewMetadataProjection)
}

func (r *SessionTransport) prepareSessionView(ctx context.Context, id, projection string) (PreparedSessionView, error) {
	info, err := r.confirmedSessionViewInfo(ctx, id, projection)
	if projection != "" && r.selectedSessionHistory && unsupportedObservationProjection(err) {
		projection = ""
		info, err = r.confirmedSessionViewInfo(ctx, id, projection)
	}
	if err != nil {
		return nil, err
	}
	child, cancel := context.WithCancel(ctx)
	return &remotePreparedView{runtime: r, info: info, metadataOnly: r.selectedSessionHistory && projection != "", ctx: func() context.Context { return child }, cancel: cancel}, nil
}

type remotePreparedView struct {
	mu           sync.Mutex
	runtime      *SessionTransport
	info         PreparedSessionViewInfo
	ctx          func() context.Context // immutable confirmed preparation lifetime
	cancel       context.CancelFunc
	terminal     bool
	metadataOnly bool
	committed    *CommittedSessionView
}

func (p *remotePreparedView) Info() PreparedSessionViewInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	return cloneSessionViewInfo(p.info)
}

func (p *remotePreparedView) Abort() {
	// Client preparation owns no server reservations. Cancellation is enough;
	// Commit checks this lifetime and owns any in-flight request cleanup.
	p.cancel()
}

func (p *remotePreparedView) Commit(ctx context.Context) (CommittedSessionView, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.committed != nil {
		return cloneCommittedSessionView(*p.committed), nil
	}
	if p.terminal || p.ctx().Err() != nil {
		return CommittedSessionView{}, context.Canceled
	}
	p.terminal = true
	requestCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(p.ctx(), cancel)
	defer stop()
	defer cancel()
	defer p.cancel()
	var response struct {
		api.SessionOpened[PreparedSessionViewInfo, SessionState]

		Projection string `json:"projection"`
	}
	confirmation := p.info.Confirmation()
	endpoint := api.SessionAPIPath + "/" + url.PathEscape(p.info.SessionID) + "?view=open-view"
	edit := SessionEdit{Kind: SessionEditOpenView, ViewConfirmation: &confirmation}
	var err error
	if p.metadataOnly {
		err = p.runtime.client.sessionJSON(requestCtx, http.MethodPatch, endpoint+"&projection="+api.SessionViewMetadataProjection, edit, &response)
	}
	if !p.metadataOnly || unsupportedObservationProjection(err) {
		err = p.runtime.client.sessionJSON(requestCtx, http.MethodPatch, endpoint, edit, &response)
	}
	if err != nil {
		return CommittedSessionView{}, err
	}
	if response.Version != sessionWireVersion || response.View != "open-view" {
		return CommittedSessionView{}, UnsupportedSessionOperation(p.info.SessionID, "open_view")
	}
	if response.Projection != "" && response.Projection != api.SessionViewMetadataProjection {
		return CommittedSessionView{}, errors.New("invalid open-view projection")
	}
	if response.Projection == api.SessionViewMetadataProjection && response.Info.Session != nil {
		if !p.metadataOnly || response.Info.Session.ItemCount() != 0 {
			return CommittedSessionView{}, errors.New("invalid metadata-only open-view")
		}
		if response.Info.Attach != nil {
			response.Info.Attach.Session = response.Info.Session.Clone()
		}
	}
	info, err := p.runtime.validateSessionViewInfo(p.info.SessionID, response.Info)
	if err != nil {
		return CommittedSessionView{}, err
	}
	metadata := remoteSessionMetadata(response.Metadata).runtime()
	status := SessionStatus(response.Status)
	committedConfirmation := info.Confirmation()
	// The canonical owner resolves an omitted stored model during publication.
	if confirmation.Binding.Model == "" {
		committedConfirmation.Binding.Model = ""
	}
	if committedConfirmation != confirmation || metadata.SessionID != info.SessionID || metadata.AgentName != info.ActiveAgentName || metadata.Model != info.Binding.Model || status.SessionID != info.SessionID || status.AgentName != info.ActiveAgentName || status.State == "" {
		return CommittedSessionView{}, errors.New("committed session view binding changed")
	}
	handle := &remoteSession{runtime: p.runtime, sessionID: info.SessionID, metadata: metadata}
	result := CommittedSessionView{SessionHandle: handle, Info: info, Metadata: metadata, Status: status}
	p.committed = &result
	return cloneCommittedSessionView(result), nil
}

func (s *remoteSession) SetTodoDescription(ctx context.Context, id, expectedDescription, description string) ([]session.Todo, error) {
	if !s.Metadata().Capabilities.TodoEditing {
		return nil, sessionUnsupported(s.ID(), SessionOperationSetTodoDescription)
	}
	return s.editTodo(ctx, id, api.SessionTodoPatch{Description: &description, ExpectedDescription: &expectedDescription})
}

// RegisterSource asks an authenticated Kit API to admit an accessible workspace
// YAML file and returns its opaque source identity and immutable revision.
func (c *Client) RegisterSource(ctx context.Context, path, workingDir string) (api.SourceRegistration, error) {
	var result api.SourceRegistration
	err := c.sessionJSON(ctx, http.MethodPost, api.SourceRegistrationPath, api.SourceRegistrationRequest{Path: path, WorkingDir: workingDir}, &result)
	if err != nil {
		return api.SourceRegistration{}, err
	}
	if result.SourceID == "" || result.Revision == "" {
		return api.SourceRegistration{}, errors.New("source registration response is incomplete")
	}
	return result, nil
}
