package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/api"
	"github.com/docker/docker-agent/pkg/config/types"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/subagent"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	todotool "github.com/docker/docker-agent/pkg/tools/builtin/todo"
)

type (
	SessionToolsInfo     = api.SessionToolsInfo
	SessionToolsetStatus = api.SessionToolsetStatus
)

type SessionToolInspector interface {
	InspectTools(context.Context) (SessionToolsInfo, error)
}

// SessionExecutableToolProvider returns executable tools from a local
// session's pinned Team revision. Handlers reacquire that exact revision when
// invoked; callers cannot retarget them to the runtime's constructor Team.
type SessionExecutableToolProvider interface {
	SessionExecutableTools(context.Context) ([]tools.Tool, error)
}

func (h *sessionHandle) SessionExecutableTools(ctx context.Context) ([]tools.Tool, error) {
	binding := h.driver.activeBinding()
	if err := h.driver.validateBinding(ctx, binding); err != nil {
		return nil, err
	}
	sess := h.driver.sessionMeta()
	opCtx, release, err := h.runtime.captureEnvironmentForOperation(ctx, sess)
	if err != nil {
		return nil, err
	}
	defer release()
	tm := h.runtime.teamForContext(opCtx, sess)
	if tm == nil {
		return nil, errors.New("session has no pinned team environment")
	}
	a, err := tm.Agent(binding.agentName)
	if err != nil {
		return nil, err
	}
	toolsForAgent, err := a.Tools(todotool.WithBindings(opCtx, h.runtime.todoBindingsForTeam(tm)))
	if err != nil {
		return nil, err
	}
	toolsForAgent = addAsyncChildTools(sess, toolsForAgent)
	toolsForAgent = addListAgentsTool(sess, a, toolsForAgent)
	toolsForAgent = addConfiguredSubagentTools(sess, a, tm, toolsForAgent)
	toolsForAgent = enrichSpawnToolDescription(a, toolsForAgent, h.runtime.allowedFromAgentForTeam(tm, a))
	toolsForAgent = a.FilterTools(toolsForAgent)
	toolsForAgent = append(toolsForAgent, h.runtime.teamEditDefinitions(opCtx, sess, a)...)
	toolsForAgent = filterExcludedTools(toolsForAgent, sess.ExcludedTools)
	for index := range toolsForAgent {
		toolName := toolsForAgent[index].Name
		if toolsForAgent[index].Handler == nil && (toolName == subagent.ToolListAgents || toolName == subagent.ToolSendMessage) {
			toolsForAgent[index].Handler = func(callCtx context.Context, call tools.ToolCall, toolRuntime tools.Runtime) (*tools.ToolCallResult, error) {
				if call.Function.Name != toolName {
					return tools.ResultError("tool name does not match the authorized executable tool"), nil
				}
				handler, ok := h.runtime.toolMap[toolName]
				if !ok {
					return nil, fmt.Errorf("authorized tool %q has no runtime handler", toolName)
				}
				return handler(callCtx, h.driver.sessionMeta(), call, nil, toolRuntime)
			}
		}
	}
	for index := range toolsForAgent {
		underlying := toolsForAgent[index].Handler
		if underlying == nil {
			continue
		}
		toolsForAgent[index].Handler = func(callCtx context.Context, call tools.ToolCall, toolRuntime tools.Runtime) (*tools.ToolCallResult, error) {
			callSess := h.driver.sessionMeta()
			runCtx, releaseRun, err := h.runtime.captureEnvironmentForOperation(callCtx, callSess)
			if err != nil {
				return nil, err
			}
			defer releaseRun()
			currentBinding := h.driver.activeBinding()
			if currentBinding.version != binding.version || currentBinding.agentName != binding.agentName {
				return nil, &SessionError{Kind: SessionErrorStale, SessionID: h.sessionID, Operation: "active_binding"}
			}
			if current := h.runtime.teamForContext(runCtx, callSess); current != tm {
				return nil, &SessionError{Kind: SessionErrorStale, SessionID: h.sessionID, Operation: "active_environment"}
			}
			return underlying(runCtx, call, toolRuntime)
		}
	}
	if err := h.driver.validateBinding(ctx, binding); err != nil {
		return nil, err
	}
	return toolsForAgent, nil
}

type SessionToolsetController interface {
	RestartToolset(context.Context, string) error
}
type SessionPermissionsInspector interface {
	EffectivePermissions(context.Context) (SessionPermissionsInfo, error)
}
type SessionPermissionsInfo struct {
	Policy        session.SafetyPolicy       `json:"policy"`
	ToolsApproved bool                       `json:"tools_approved"`
	Source        *PermissionsInfo           `json:"source,omitempty"`
	Session       *session.PermissionsConfig `json:"session,omitempty"`
}
type SessionMCPPrompts interface {
	MCPPrompts(context.Context) (map[string]tools.PromptInfo, error)
	ExecuteMCPPrompt(context.Context, string, map[string]string) (string, error)
}
type (
	BranchOptions   = api.SessionBranchRequest
	SessionBrancher interface {
		BranchSession(ctx context.Context, id string, options BranchOptions) (SessionHandle, *session.Session, error)
	}
)

// SnapshotProof proves a positional cut refers to exactly the displayed item
// sequence, including summaries and embedded sub-sessions. Safety and other
// metadata are deliberately excluded: branches inherit their current values.
func SnapshotProof(sess *session.Session) string {
	if sess == nil {
		return ""
	}
	data, err := json.Marshal(sess.MessagesSnapshot())
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (h *sessionHandle) InspectTools(ctx context.Context) (SessionToolsInfo, error) {
	binding := h.driver.activeBinding()
	sess := h.driver.sessionMeta()
	tm := h.runtime.teamForSession(sess)
	available, err := h.runtime.AgentToolsForTeam(ctx, tm, binding.agentName)
	if err != nil {
		return SessionToolsInfo{}, err
	}
	available = enrichSpawnToolDescription(mustTeamAgent(tm, binding.agentName), available, h.runtime.allowedFromAgentForTeam(tm, mustTeamAgent(tm, binding.agentName)))
	// Runtime-provided team-edit tools participate in the same inspected
	// permission surface as the tools offered on an active turn.
	operationCtx, releaseEnvironment, captureErr := h.runtime.captureEnvironmentForOperation(ctx, sess)
	if captureErr != nil {
		return SessionToolsInfo{}, captureErr
	}
	available = append(available, h.runtime.teamEditDefinitions(operationCtx, sess, mustTeamAgent(tm, binding.agentName))...)
	releaseEnvironment()
	// Descriptors must never grant execution authority to callers.
	available = slices.Clone(available)
	for i := range available {
		available[i].Handler = nil
	}
	statuses := h.runtime.AgentToolsetStatusesForTeam(tm, binding.agentName)
	out := SessionToolsInfo{Tools: available, Statuses: make([]SessionToolsetStatus, 0, len(statuses))}
	for _, status := range statuses {
		safeError := ""
		if status.LastError != nil {
			safeError = "toolset unavailable"
		}
		out.Statuses = append(out.Statuses, SessionToolsetStatus{Name: status.Name, Kind: status.Kind, Description: status.Description, State: status.State, LastError: safeError, RestartCount: status.RestartCount, Restartable: status.Restartable})
	}
	if err := h.driver.validateBinding(ctx, binding); err != nil {
		return SessionToolsInfo{}, err
	}
	return out, nil
}

func (h *sessionHandle) RestartToolset(ctx context.Context, name string) error {
	binding := h.driver.activeBinding()
	a, err := h.runtime.teamForSession(h.driver.sessionMeta()).Agent(binding.agentName)
	if err != nil {
		return err
	}
	for _, ts := range a.ToolSets() {
		if nameFor(ts, tools.DescribeToolSet(ts)) == name {
			if restartable, ok := tools.As[tools.Restartable](ts); ok {
				if err := h.driver.validateBinding(ctx, binding); err != nil {
					return err
				}
				if err := restartable.Restart(ctx); err != nil {
					return err
				}
				return h.driver.validateBinding(ctx, binding)
			}
		}
	}
	return sessionUnsupported(h.ID(), "restart_toolset")
}

func (h *sessionHandle) EffectivePermissions(ctx context.Context) (SessionPermissionsInfo, error) {
	if err := ctx.Err(); err != nil {
		return SessionPermissionsInfo{}, err
	}
	sess := h.driver.sessionMeta()
	approved, policy, rules := sess.SafetySettings()
	policy = policy.Normalize()
	if policy == "" && approved {
		policy = session.SafetyPolicyAutonomous
	}
	return SessionPermissionsInfo{Policy: policy, ToolsApproved: approved, Source: h.runtime.PermissionsInfoForTeam(h.runtime.teamForSession(sess)), Session: rules}, nil
}

type boundPrompt struct {
	info    tools.PromptInfo
	toolset mcpPromptToolset
	binding activeSessionBinding
}

func (h *sessionHandle) boundPrompts(ctx context.Context) (map[string]boundPrompt, error) {
	binding := h.driver.activeBinding()
	a, err := h.runtime.teamForSession(h.driver.sessionMeta()).Agent(binding.agentName)
	if err != nil {
		return nil, err
	}
	result := make(map[string]boundPrompt)
	// Qualify every discovery key by its active-agent toolset index.
	// Names may contain slashes; execution passes the original name unchanged.
	for i, ts := range a.ToolSets() {
		if provider, ok := tools.As[mcpPromptToolset](ts); ok {
			prompts, err := provider.ListPrompts(ctx)
			if err != nil {
				return nil, err
			}
			for _, prompt := range prompts {
				result[strconv.Itoa(i)+"/"+prompt.Name] = boundPrompt{prompt, provider, binding}
			}
		}
	}
	return result, h.driver.validateBinding(ctx, binding)
}

func (h *sessionHandle) MCPPrompts(ctx context.Context) (map[string]tools.PromptInfo, error) {
	prompts, err := h.boundPrompts(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]tools.PromptInfo, len(prompts))
	for key, prompt := range prompts {
		out[key] = prompt.info
	}
	return out, nil
}

func (h *sessionHandle) ExecuteMCPPrompt(ctx context.Context, key string, args map[string]string) (string, error) {
	prompts, err := h.boundPrompts(ctx)
	if err != nil {
		return "", err
	}
	prompt, ok := prompts[key]
	if !ok {
		return "", &SessionError{Kind: SessionErrorNotFound, SessionID: h.ID(), Operation: "mcp_prompt"}
	}
	result, err := prompt.toolset.GetPrompt(ctx, prompt.info.Name, args)
	if err != nil {
		return "", err
	}
	if err := h.driver.validateBinding(ctx, prompt.binding); err != nil {
		return "", err
	}
	if result == nil || len(result.Messages) == 0 {
		return "No content returned from MCP prompt", nil
	}
	var content strings.Builder
	for i, msg := range result.Messages {
		if i > 0 {
			content.WriteString("\n\n")
		}
		if text, ok := msg.Content.(*mcp.TextContent); ok {
			content.WriteString(text.Text)
		} else {
			fmt.Fprintf(&content, "[Non-text content: %T]", msg.Content)
		}
	}
	return content.String(), nil
}

func (v *localSessionRuntimeView) BranchSession(ctx context.Context, id string, options BranchOptions) (SessionHandle, *session.Session, error) {
	driver, ok := v.runtime.sessionDrivers.Lookup(id)
	if !ok {
		return nil, nil, &SessionError{Kind: SessionErrorNotFound, SessionID: id, Operation: "branch"}
	}
	// Existing switch admission supplies a locked, settled root snapshot. No
	// turn can mutate the item sequence while this snapshot is being taken.
	original, agentName, model, err := driver.cloneForBranch(ctx)
	if err != nil {
		return nil, nil, err
	}
	position := len(original.MessagesSnapshot())
	if options.Position != nil {
		if options.ExpectedSnapshot == "" || options.ExpectedSnapshot != SnapshotProof(original) {
			return nil, nil, &SessionError{Kind: SessionErrorStale, SessionID: id, Operation: "branch"}
		}
		position = *options.Position
	}
	if position < 0 || position > len(original.MessagesSnapshot()) {
		return nil, nil, &SessionError{Kind: SessionErrorInvalid, SessionID: id, Operation: "branch"}
	}
	branched, err := session.BranchSession(original, position)
	if err != nil {
		return nil, nil, err
	}
	branched.AgentName = agentName
	if model != "" {
		if branched.AgentModelOverrides == nil {
			branched.AgentModelOverrides = make(map[string]string)
		}
		branched.AgentModelOverrides[agentName] = model
	}
	branched.SetAttribute(SessionAgentAttribute, branched.AgentName)
	handle, err := v.CreateSession(ctx, branched, SessionBinding{AgentName: branched.AgentName, Model: model})
	return handle, branched, err
}

func (r *LocalRuntime) BranchSession(ctx context.Context, id string, options BranchOptions) (SessionHandle, *session.Session, error) {
	return (&localSessionRuntimeView{runtime: r}).BranchSession(ctx, id, options)
}

// SessionViewInfoReader confirms persisted identity and view policy without
// reserving, publishing, restoring, or starting canonical execution.
// Runtime decorators must forward it with the same owner lifetime as preparation.
type SessionViewInfoReader interface {
	ConfirmedSessionViewInfo(ctx context.Context, sessionID string) (PreparedSessionViewInfo, error)
}

var (
	_ SessionViewInfoReader = (*localSessionRuntimeView)(nil)
	_ SessionViewPreparer   = (*localSessionRuntimeView)(nil)
)

// cloneForBranch captures model and transcript under the same owner lock.
func (d *sessionDriver) cloneForBranch(ctx context.Context) (*session.Session, string, string, error) {
	if err := d.ensureHistory(ctx); err != nil {
		return nil, "", "", err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.admitLocked(SessionOperationSwitchAgent); err != nil {
		return nil, "", "", err
	}
	if d.sess == nil || d.sess.ParentID != "" {
		return nil, "", "", sessionUnsupported(d.sessionIDLocked(), "branch")
	}
	snapshot := d.sess.Clone()
	boundAgent := snapshot.AttributesSnapshot()[SessionAgentAttribute]
	if boundAgent == "" {
		boundAgent = d.AgentNameLocked()
	}
	return snapshot, boundAgent, d.modelRef, nil
}

// SessionAgentInfoProvider supplies bound presentation metadata without exposing
// global runtime selection. UI callers fetch this asynchronously and cache it.
type SessionAgentInfoProvider interface {
	SessionAgentInfo(context.Context) (SessionAgentInfo, error)
}
type SessionAgentInfo struct {
	Agent    *AgentInfoEvent `json:"agent,omitempty"`
	Team     *TeamInfoEvent  `json:"team,omitempty"`
	Commands types.Commands  `json:"commands,omitempty"`
}

func (h *sessionHandle) SessionAgentInfo(ctx context.Context) (SessionAgentInfo, error) {
	if err := ctx.Err(); err != nil {
		return SessionAgentInfo{}, err
	}
	binding := h.driver.activeBinding()
	a, err := h.runtime.teamForSession(h.driver.sessionMeta()).Agent(binding.agentName)
	if err != nil {
		return SessionAgentInfo{}, err
	}
	out := SessionAgentInfo{Commands: maps.Clone(a.Commands())}
	infoCtx := withHarnessEffortOverride(ctx, binding.harness)
	h.runtime.emitAgentAndTeamInfo(agent.WithContextModels(infoCtx, binding.agentName, binding.models), a, func(event Event) bool {
		switch event := event.(type) {
		case *AgentInfoEvent:
			out.Agent = event
		case *TeamInfoEvent:
			out.Team = event
		}
		return ctx.Err() == nil
	})
	if err := h.driver.validateBinding(ctx, binding); err != nil {
		return SessionAgentInfo{}, err
	}
	return out, nil
}

// SessionIDCreator creates a fresh root with an explicit caller-selected ID.
// Ordinary CreateSession leaves identity allocation to the runtime. Transports
// must negotiate this optional capability before issuing a create mutation.
type SessionIDCreator interface {
	CreateSessionWithID(context.Context, *session.Session, SessionBinding, string) (SessionHandle, error)
}

func mustTeamAgent(tm *team.Team, name string) *agent.Agent {
	if tm == nil {
		return nil
	}
	a, _ := tm.Agent(name)
	return a
}
