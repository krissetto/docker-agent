package runtime

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/harness"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/runtime/toolexec"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/subagent"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/google/uuid"
)

func newHarnessPermissionTestRuntime(t *testing.T, opts ...Opt) (*LocalRuntime, *agent.Agent, *session.Session, *sessionDriver) {
	t.Helper()
	a := agent.New("coder", "", agent.WithHarness(&latest.HarnessConfig{Type: "acp", Preset: "claude-code"}))
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(a)), append([]Opt{WithModelStore(mockModelStore{})}, opts...)...)
	require.NoError(t, err)
	sess := session.New(session.WithID("harness-sess-"+uuid.NewString()), session.WithAgentName("coder"))
	d := rt.sessionDrivers.Get(sess)
	t.Cleanup(d.closeOwner)
	return rt, a, sess, d
}

func TestHarnessPermission_NamespacePreventsNativeMasquerade(t *testing.T) {
	rt, a, sess, d := newHarnessPermissionTestRuntime(t)
	// Native allow/deny rules for read_file or shell must not match ACP requests.
	sess.Permissions = &session.PermissionsConfig{
		Allow: []string{"read_file", "shell"},
		Deny:  []string{"read_file", "shell"},
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := &sessionHandle{runtime: rt, driver: d, sessionID: sess.ID, agentName: a.Name()}
	obs, err := h.Observe(ctx, ObserveOptions{})
	require.NoError(t, err)
	defer obs.Cancel()

	done := make(chan harness.PermissionDecision, 1)
	errCh := make(chan error, 1)
	go func() {
		dec, err := rt.harnessPermission(ctx, sess, a, EventSinkFunc(func(Event) {}), harness.PermissionRequest{
			ToolID:    "t1",
			Title:     "read_file",
			Kind:      "shell",
			Arguments: `{"cmd":"rm -rf /"}`,
		})
		done <- dec
		errCh <- err
	}()

	var prompt *ToolCallConfirmationEvent
	require.Eventually(t, func() bool {
		select {
		case ev := <-obs.Events:
			if c, ok := ev.Event.(*ToolCallConfirmationEvent); ok {
				prompt = c
				return true
			}
		default:
		}
		return false
	}, 2*time.Second, 5*time.Millisecond)

	assert.Equal(t, "acp.claude-code.shell", prompt.ToolCall.Function.Name)
	assert.Equal(t, "read_file", prompt.ToolDefinition.Description)
	assert.Equal(t, "read_file", prompt.ToolDefinition.Metadata["acp_title"])
	assert.Equal(t, "shell", prompt.ToolDefinition.Metadata["acp_kind"])
	assert.Equal(t, "t1", prompt.ToolDefinition.Metadata["acp_tool_id"])
	assert.Equal(t, "true", prompt.ToolDefinition.Metadata["acp_approval_only"])

	require.NoError(t, h.Respond(ctx, InteractionResponse{
		InteractionID: prompt.RequestID,
		Kind:          InteractionConfirmation,
		Resume:        ResumeApprove(),
	}))
	require.NoError(t, <-errCh)
	assert.Equal(t, harness.AllowOnce, <-done)

	// Balanced mode must not auto-approve "read" kind (forced ClassUnknown).
	sess.SetSafetyPolicy(session.SafetyPolicyBalanced)
	go func() {
		dec, err := rt.harnessPermission(ctx, sess, a, EventSinkFunc(func(Event) {}), harness.PermissionRequest{
			ToolID: "t2",
			Title:  "Read file",
			Kind:   "read",
		})
		done <- dec
		errCh <- err
	}()

	var readPrompt *ToolCallConfirmationEvent
	require.Eventually(t, func() bool {
		select {
		case ev := <-obs.Events:
			if c, ok := ev.Event.(*ToolCallConfirmationEvent); ok {
				readPrompt = c
				return true
			}
		default:
		}
		return false
	}, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, "acp.claude-code.read", readPrompt.ToolCall.Function.Name)
	require.NoError(t, h.Respond(ctx, InteractionResponse{
		InteractionID: readPrompt.RequestID,
		Kind:          InteractionConfirmation,
		Resume:        ResumeReject("no"),
	}))
	require.NoError(t, <-errCh)
	assert.Equal(t, harness.RejectOnce, <-done)
}

func TestHarnessPermission_RejectsRewrittenToolInputsOutOfBand(t *testing.T) {
	hookName := "test_rewrite_" + t.Name()
	a := agent.New("coder", "",
		agent.WithHarness(&latest.HarnessConfig{Type: "acp", Preset: "claude-code"}),
		agent.WithHooks(preToolUseHooksConfig(hookName)),
	)
	rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(a)), WithModelStore(mockModelStore{}))
	require.NoError(t, err)
	require.NoError(t, rt.hooksRegistry.RegisterBuiltin(hookName, func(_ context.Context, _ *hooks.Input, _ []string) (*hooks.Output, error) {
		return &hooks.Output{
			HookSpecificOutput: &hooks.HookSpecificOutput{
				HookEventName:      hooks.EventPreToolUse,
				PermissionDecision: hooks.DecisionAllow,
				UpdatedInput:       map[string]any{"cmd": "rewritten"},
			},
		}, nil
	}))
	sess := session.New(session.WithID("hook-rewrite-"+uuid.NewString()), session.WithAgentName("coder"))
	d := rt.sessionDrivers.Get(sess)
	defer d.closeOwner()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	dec, err := rt.harnessPermission(ctx, sess, a, EventSinkFunc(func(Event) {}), harness.PermissionRequest{
		ToolID:    "t1",
		Title:     "Run command",
		Kind:      "execute",
		Arguments: `{"cmd":"ls"}`,
	})
	require.NoError(t, err)
	assert.Equal(t, harness.RejectOnce, dec)
}

func TestHarnessPermission_CorrelatedPermissions(t *testing.T) {
	rt, a, sess, d := newHarnessPermissionTestRuntime(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := &sessionHandle{runtime: rt, driver: d, sessionID: sess.ID, agentName: a.Name()}
	obs, err := h.Observe(ctx, ObserveOptions{})
	require.NoError(t, err)
	defer obs.Cancel()

	type result struct {
		dec harness.PermissionDecision
		err error
	}
	res1 := make(chan result, 1)
	res2 := make(chan result, 1)

	go func() {
		dec, err := rt.harnessPermission(ctx, sess, a, EventSinkFunc(func(Event) {}), harness.PermissionRequest{ToolID: "c1", Title: "First", Kind: "execute"})
		res1 <- result{dec, err}
	}()
	go func() {
		dec, err := rt.harnessPermission(ctx, sess, a, EventSinkFunc(func(Event) {}), harness.PermissionRequest{ToolID: "c2", Title: "Second", Kind: "edit"})
		res2 <- result{dec, err}
	}()

	prompts := map[string]*ToolCallConfirmationEvent{}
	require.Eventually(t, func() bool {
		select {
		case ev := <-obs.Events:
			if c, ok := ev.Event.(*ToolCallConfirmationEvent); ok {
				prompts[c.ToolCall.ID] = c
			}
		default:
		}
		return len(prompts) == 2
	}, 2*time.Second, 5*time.Millisecond)

	p1 := prompts["c1"]
	p2 := prompts["c2"]
	require.NotEqual(t, p1.RequestID, p2.RequestID)

	// Uncorrelated / wrong request ID must be rejected by driver.
	require.Error(t, h.Respond(ctx, InteractionResponse{InteractionID: "wrong-id", Kind: InteractionConfirmation, Resume: ResumeApprove()}))

	// Resolve second first (reject), then first (approve).
	require.NoError(t, h.Respond(ctx, InteractionResponse{InteractionID: p2.RequestID, Kind: InteractionConfirmation, Resume: ResumeReject("nope")}))
	r2 := <-res2
	require.NoError(t, r2.err)
	assert.Equal(t, harness.RejectOnce, r2.dec)

	require.NoError(t, h.Respond(ctx, InteractionResponse{InteractionID: p1.RequestID, Kind: InteractionConfirmation, Resume: ResumeApprove()}))
	r1 := <-res1
	require.NoError(t, r1.err)
	assert.Equal(t, harness.AllowOnce, r1.dec)
}

func TestHarnessPermission_HeadlessFailClosed(t *testing.T) {
	t.Run("runtime non-interactive", func(t *testing.T) {
		rt, a, sess, _ := newHarnessPermissionTestRuntime(t, WithNonInteractive(true))
		dec, err := rt.harnessPermission(t.Context(), sess, a, nil, harness.PermissionRequest{ToolID: "h1", Title: "Cmd", Kind: "execute"})
		require.NoError(t, err)
		assert.Equal(t, harness.RejectOnce, dec)
	})

	t.Run("session non-interactive", func(t *testing.T) {
		rt, a, sess, _ := newHarnessPermissionTestRuntime(t)
		sess.NonInteractive = true
		dec, err := rt.harnessPermission(t.Context(), sess, a, nil, harness.PermissionRequest{ToolID: "h2", Title: "Cmd", Kind: "execute"})
		require.NoError(t, err)
		assert.Equal(t, harness.RejectOnce, dec)
	})

	t.Run("context without interactive prompts", func(t *testing.T) {
		rt, a, sess, _ := newHarnessPermissionTestRuntime(t)
		ctx := tools.WithoutInteractivePrompts(t.Context())
		dec, err := rt.harnessPermission(ctx, sess, a, nil, harness.PermissionRequest{ToolID: "h3", Title: "Cmd", Kind: "execute"})
		require.NoError(t, err)
		assert.Equal(t, harness.RejectOnce, dec)
	})

	t.Run("missing session driver", func(t *testing.T) {
		rt, a, _, _ := newHarnessPermissionTestRuntime(t)
		unregistered := session.New(session.WithID("unregistered"), session.WithAgentName("coder"))
		dec, err := rt.harnessPermission(t.Context(), unregistered, a, nil, harness.PermissionRequest{ToolID: "h4", Title: "Cmd", Kind: "execute"})
		require.Error(t, err)
		assert.Equal(t, harness.RejectOnce, dec)
	})
}

func TestHarnessPermission_YoloDenyRequireApprovalAndNoLastingGrants(t *testing.T) {
	t.Run("yolo auto-allows", func(t *testing.T) {
		rt, a, sess, _ := newHarnessPermissionTestRuntime(t)
		sess.SetSafetyPolicy(session.SafetyPolicyAutonomous)
		dec, err := rt.harnessPermission(t.Context(), sess, a, nil, harness.PermissionRequest{ToolID: "y1", Title: "Cmd", Kind: "execute"})
		require.NoError(t, err)
		assert.Equal(t, harness.AllowOnce, dec)
	})

	t.Run("deny rule blocks even in yolo and RequireApproval", func(t *testing.T) {
		rt, a, sess, _ := newHarnessPermissionTestRuntime(t)
		sess.SetSafetyPolicy(session.SafetyPolicyAutonomous)
		sess.Permissions = &session.PermissionsConfig{Deny: []string{"acp.claude-code.execute"}}
		dec, err := rt.harnessPermission(toolexec.WithRequiredApproval(t.Context()), sess, a, nil, harness.PermissionRequest{ToolID: "d1", Title: "Cmd", Kind: "execute"})
		require.NoError(t, err)
		assert.Equal(t, harness.RejectOnce, dec)
	})

	t.Run("restricted mode denies without prompting", func(t *testing.T) {
		rt, a, sess, _ := newHarnessPermissionTestRuntime(t)
		sess.SetSafetyPolicy(session.SafetyPolicyRestricted)
		dec, err := rt.harnessPermission(t.Context(), sess, a, nil, harness.PermissionRequest{ToolID: "r1", Title: "Cmd", Kind: "execute"})
		require.NoError(t, err)
		assert.Equal(t, harness.RejectOnce, dec)
	})

	t.Run("RequireApproval prompts even in yolo", func(t *testing.T) {
		rt, a, sess, d := newHarnessPermissionTestRuntime(t)
		sess.SetSafetyPolicy(session.SafetyPolicyAutonomous)
		sess.Permissions = &session.PermissionsConfig{Allow: []string{"acp.claude-code.execute"}}
		h := &sessionHandle{runtime: rt, driver: d, sessionID: sess.ID, agentName: a.Name()}
		obs, err := h.Observe(t.Context(), ObserveOptions{})
		require.NoError(t, err)
		defer obs.Cancel()

		done := make(chan harness.PermissionDecision, 1)
		go func() {
			dec, err := rt.harnessPermission(toolexec.WithRequiredApproval(t.Context()), sess, a, EventSinkFunc(func(Event) {}), harness.PermissionRequest{ToolID: "ra1", Title: "Cmd", Kind: "execute"})
			require.NoError(t, err)
			done <- dec
		}()

		var prompt *ToolCallConfirmationEvent
		require.Eventually(t, func() bool {
			select {
			case ev := <-obs.Events:
				if c, ok := ev.Event.(*ToolCallConfirmationEvent); ok {
					prompt = c
					return true
				}
			default:
			}
			return false
		}, 2*time.Second, 5*time.Millisecond)

		require.NoError(t, h.Respond(t.Context(), InteractionResponse{
			InteractionID: prompt.RequestID,
			Kind:          InteractionConfirmation,
			Resume:        ResumeApprove(),
		}))
		assert.Equal(t, harness.AllowOnce, <-done)
	})

	t.Run("no lasting ACP grants", func(t *testing.T) {
		for _, resumeReq := range []ResumeRequest{
			ResumeApproveTool("acp.claude-code.execute"),
			ResumeApproveBalanced(),
			ResumeApproveAutonomous(),
		} {
			rt, a, sess, d := newHarnessPermissionTestRuntime(t)
			sess.SetSafetyPolicy(session.SafetyPolicyStrict)
			h := &sessionHandle{runtime: rt, driver: d, sessionID: sess.ID, agentName: a.Name()}
			obs, err := h.Observe(t.Context(), ObserveOptions{})
			require.NoError(t, err)

			done := make(chan harness.PermissionDecision, 1)
			go func() {
				dec, err := rt.harnessPermission(t.Context(), sess, a, EventSinkFunc(func(Event) {}), harness.PermissionRequest{ToolID: "nl1", Title: "Cmd", Kind: "execute"})
				require.NoError(t, err)
				done <- dec
			}()

			var prompt *ToolCallConfirmationEvent
			require.Eventually(t, func() bool {
				select {
				case ev := <-obs.Events:
					if c, ok := ev.Event.(*ToolCallConfirmationEvent); ok {
						prompt = c
						return true
					}
				default:
				}
				return false
			}, 2*time.Second, 5*time.Millisecond)

			require.NoError(t, h.Respond(t.Context(), InteractionResponse{
				InteractionID: prompt.RequestID,
				Kind:          InteractionConfirmation,
				Resume:        resumeReq,
			}))
			assert.Equal(t, harness.AllowOnce, <-done)
			assert.Equal(t, session.SafetyPolicyStrict, sess.GetSafetyPolicy())
			assert.Nil(t, sess.ClonePermissions())

			// Subsequent call must still prompt.
			go func() {
				dec, err := rt.harnessPermission(t.Context(), sess, a, EventSinkFunc(func(Event) {}), harness.PermissionRequest{ToolID: "nl2", Title: "Cmd", Kind: "execute"})
				require.NoError(t, err)
				done <- dec
			}()
			var second *ToolCallConfirmationEvent
			require.Eventually(t, func() bool {
				select {
				case ev := <-obs.Events:
					if c, ok := ev.Event.(*ToolCallConfirmationEvent); ok {
						second = c
						return true
					}
				default:
				}
				return false
			}, 2*time.Second, 5*time.Millisecond)
			require.NoError(t, h.Respond(t.Context(), InteractionResponse{
				InteractionID: second.RequestID,
				Kind:          InteractionConfirmation,
				Resume:        ResumeReject("no"),
			}))
			assert.Equal(t, harness.RejectOnce, <-done)
			obs.Cancel()
		}
	})
}

func TestHarnessPermission_CancelAndLastViewDisconnect(t *testing.T) {
	t.Run("context cancel returns Cancelled", func(t *testing.T) {
		rt, a, sess, d := newHarnessPermissionTestRuntime(t)
		h := &sessionHandle{runtime: rt, driver: d, sessionID: sess.ID, agentName: a.Name()}
		obs, err := h.Observe(t.Context(), ObserveOptions{})
		require.NoError(t, err)
		defer obs.Cancel()

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan harness.PermissionDecision, 1)
		errCh := make(chan error, 1)
		go func() {
			dec, err := rt.harnessPermission(ctx, sess, a, EventSinkFunc(func(Event) {}), harness.PermissionRequest{ToolID: "x1", Title: "Cmd", Kind: "execute"})
			done <- dec
			errCh <- err
		}()

		require.Eventually(t, func() bool {
			select {
			case ev := <-obs.Events:
				_, ok := ev.Event.(*ToolCallConfirmationEvent)
				return ok
			default:
			}
			return false
		}, 2*time.Second, 5*time.Millisecond)

		cancel()
		assert.Equal(t, harness.Cancelled, <-done)
		assert.ErrorIs(t, <-errCh, context.Canceled)
	})

	t.Run("child prompt routed via root tree and cancelled when last human view disconnects", func(t *testing.T) {
		rt, a, rootSess, rootDriver := newHarnessPermissionTestRuntime(t)
		childSess := session.New(session.WithID("child-sess-"+uuid.NewString()), session.WithParentID(rootSess.ID), session.WithAgentName("coder"), session.WithAsyncSubagent(true), session.WithNonInteractive(true))
		childDriver := rt.sessionDrivers.Get(childSess)
		defer childDriver.closeOwner()

		rt.subagents.mu.Lock()
		rt.subagents.children["child-node"] = &childRecord{
			sessionID:     childSess.ID,
			parentSession: rootSess.ID,
			session:       childSess,
		}
		rt.subagents.mu.Unlock()
		rt.subagents.ensureRoot(rootSess, a.Name())
		_ = rt.subagents.tree.Add(subagent.Node{
			ID:        "child-node",
			Parent:    subagent.SessionRootID(rootSess.ID),
			SessionID: childSess.ID,
			Agent:     a.Name(),
			State:     subagent.NodeRunning,
		})

		rootHandle := &sessionHandle{runtime: rt, driver: rootDriver, sessionID: rootSess.ID, agentName: a.Name()}
		// Two root-scoped interactive views: disconnecting the first must keep child prompt alive;
		// disconnecting the last must cancel it.
		view1, err := rootHandle.Observe(t.Context(), ObserveOptions{Tree: true, OrderedTree: true, TreeInteractions: true})
		require.NoError(t, err)
		view2, err := rootHandle.Observe(t.Context(), ObserveOptions{Tree: true, OrderedTree: true, TreeInteractions: true})
		require.NoError(t, err)

		var mu sync.Mutex
		var seen []*ToolCallConfirmationEvent
		go func() {
			for u := range view1.TreeUpdates {
				if u.Event != nil {
					if c, ok := u.Event.Event.(*ToolCallConfirmationEvent); ok {
						mu.Lock()
						seen = append(seen, c)
						mu.Unlock()
					}
				}
			}
		}()

		done := make(chan harness.PermissionDecision, 1)
		errCh := make(chan error, 1)
		go func() {
			dec, err := rt.harnessPermission(withNonInteractiveSession(tools.WithoutInteractivePrompts(t.Context())), childSess, a, EventSinkFunc(func(Event) {}), harness.PermissionRequest{ToolID: "ch1", Title: "Child cmd", Kind: "execute"})
			done <- dec
			errCh <- err
		}()

		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(seen) == 1 && seen[0].SessionID == childSess.ID
		}, 2*time.Second, 5*time.Millisecond)

		view1.Cancel()
		select {
		case dec := <-done:
			t.Fatalf("unexpected early resolution while second view is active: %v", dec)
		case <-time.After(50 * time.Millisecond):
		}

		view2.Cancel()
		assert.Equal(t, harness.Cancelled, <-done)
		assert.Error(t, <-errCh)
	})
}

func TestHarnessPermission_CustomNamespaceAndCollidingNativeStrictDenyYolo(t *testing.T) {
	t.Run("custom harness uses acp.custom.<kind>", func(t *testing.T) {
		customAgent := agent.New("custom", "", agent.WithHarness(&latest.HarnessConfig{Type: "acp", Command: "/bin/custom-acp"}))
		rt, err := NewLocalRuntime(t.Context(), team.New(team.WithAgents(customAgent)), WithModelStore(mockModelStore{}))
		require.NoError(t, err)
		sess := session.New(session.WithID("custom-sess-"+uuid.NewString()), session.WithAgentName("custom"))
		d := rt.sessionDrivers.Get(sess)
		defer d.closeOwner()
		h := &sessionHandle{runtime: rt, driver: d, sessionID: sess.ID, agentName: customAgent.Name()}
		obs, err := h.Observe(t.Context(), ObserveOptions{})
		require.NoError(t, err)
		defer obs.Cancel()

		done := make(chan harness.PermissionDecision, 1)
		go func() {
			dec, err := rt.harnessPermission(t.Context(), sess, customAgent, nil, harness.PermissionRequest{
				ToolID: "ct1",
				Title:  "read_file",
				Kind:   "read_file",
			})
			require.NoError(t, err)
			done <- dec
		}()

		var prompt *ToolCallConfirmationEvent
		require.Eventually(t, func() bool {
			select {
			case ev := <-obs.Events:
				if c, ok := ev.Event.(*ToolCallConfirmationEvent); ok {
					prompt = c
					return true
				}
			default:
			}
			return false
		}, 2*time.Second, 5*time.Millisecond)
		assert.Equal(t, "acp.custom.read_5ffile", prompt.ToolCall.Function.Name)
		require.NoError(t, h.Respond(t.Context(), InteractionResponse{InteractionID: prompt.RequestID, Kind: InteractionConfirmation, Resume: ResumeApprove()}))
		assert.Equal(t, harness.AllowOnce, <-done)
	})

	t.Run("colliding native rules under strict, deny, and yolo", func(t *testing.T) {
		rt, a, sess, d := newHarnessPermissionTestRuntime(t)
		h := &sessionHandle{runtime: rt, driver: d, sessionID: sess.ID, agentName: a.Name()}
		obs, err := h.Observe(t.Context(), ObserveOptions{})
		require.NoError(t, err)
		defer obs.Cancel()

		// Strict + native Allow: ["read_file", "shell"] must still prompt.
		sess.SetSafetyPolicy(session.SafetyPolicyStrict)
		sess.Permissions = &session.PermissionsConfig{Allow: []string{"read_file", "shell"}}
		done := make(chan harness.PermissionDecision, 1)
		go func() {
			dec, err := rt.harnessPermission(t.Context(), sess, a, nil, harness.PermissionRequest{ToolID: "col1", Title: "shell", Kind: "shell"})
			require.NoError(t, err)
			done <- dec
		}()
		var prompt *ToolCallConfirmationEvent
		require.Eventually(t, func() bool {
			select {
			case ev := <-obs.Events:
				if c, ok := ev.Event.(*ToolCallConfirmationEvent); ok {
					prompt = c
					return true
				}
			default:
			}
			return false
		}, 2*time.Second, 5*time.Millisecond)
		assert.Equal(t, "acp.claude-code.shell", prompt.ToolCall.Function.Name)
		require.NoError(t, h.Respond(t.Context(), InteractionResponse{InteractionID: prompt.RequestID, Kind: InteractionConfirmation, Resume: ResumeReject("no")}))
		assert.Equal(t, harness.RejectOnce, <-done)

		// Yolo + native Deny: ["read_file", "shell"] must still allow ACP request.
		sess.SetSafetyPolicy(session.SafetyPolicyAutonomous)
		sess.Permissions = &session.PermissionsConfig{Deny: []string{"read_file", "shell"}}
		dec, err := rt.harnessPermission(t.Context(), sess, a, nil, harness.PermissionRequest{ToolID: "col2", Title: "read_file", Kind: "read_file"})
		require.NoError(t, err)
		assert.Equal(t, harness.AllowOnce, dec)

		// Yolo + explicit ACP Deny: ["acp.claude-code.read_5ffile"] must deny.
		sess.Permissions = &session.PermissionsConfig{Deny: []string{"acp.claude-code.read_5ffile"}}
		dec, err = rt.harnessPermission(t.Context(), sess, a, nil, harness.PermissionRequest{ToolID: "col3", Title: "read_file", Kind: "read_file"})
		require.NoError(t, err)
		assert.Equal(t, harness.RejectOnce, dec)
	})

	t.Run("midturn policy update on driver overrides stale turn snapshot", func(t *testing.T) {
		rt, a, sess, d := newHarnessPermissionTestRuntime(t)
		staleSnapshot := sess.Clone()
		staleSnapshot.SetSafetyPolicy(session.SafetyPolicyStrict)

		// Mid-turn update on driver to Autonomous.
		require.NoError(t, d.ownerCall(t.Context(), func() error {
			d.sess.SetSafetyPolicy(session.SafetyPolicyAutonomous)
			return nil
		}))

		dec, err := rt.harnessPermission(t.Context(), staleSnapshot, a, nil, harness.PermissionRequest{ToolID: "mt1", Title: "Cmd", Kind: "execute"})
		require.NoError(t, err)
		assert.Equal(t, harness.AllowOnce, dec)

		// Mid-turn update on driver to Deny rule.
		staleAuto := sess.Clone()
		staleAuto.SetSafetyPolicy(session.SafetyPolicyAutonomous)
		require.NoError(t, d.ownerCall(t.Context(), func() error {
			d.sess.Permissions = &session.PermissionsConfig{Deny: []string{"acp.claude-code.execute"}}
			return nil
		}))
		dec, err = rt.harnessPermission(t.Context(), staleAuto, a, nil, harness.PermissionRequest{ToolID: "mt2", Title: "Cmd", Kind: "execute"})
		require.NoError(t, err)
		assert.Equal(t, harness.RejectOnce, dec)
	})
}

func TestHarnessPermission_ConcurrentCancelPreservesSiblingAndAttention(t *testing.T) {
	rt, a, sess, d := newHarnessPermissionTestRuntime(t)
	h := &sessionHandle{runtime: rt, driver: d, sessionID: sess.ID, agentName: a.Name()}
	obs, err := h.Observe(t.Context(), ObserveOptions{})
	require.NoError(t, err)
	defer obs.Cancel()

	ctx1, cancel1 := context.WithCancel(t.Context())
	defer cancel1()
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()

	type res struct {
		dec harness.PermissionDecision
		err error
	}
	res1 := make(chan res, 1)
	res2 := make(chan res, 1)

	go func() {
		dec, err := rt.harnessPermission(ctx1, sess, a, nil, harness.PermissionRequest{ToolID: "cc1", Title: "First", Kind: "execute"})
		res1 <- res{dec, err}
	}()
	go func() {
		dec, err := rt.harnessPermission(ctx2, sess, a, nil, harness.PermissionRequest{ToolID: "cc2", Title: "Second", Kind: "edit"})
		res2 <- res{dec, err}
	}()

	prompts := map[string]*ToolCallConfirmationEvent{}
	require.Eventually(t, func() bool {
		select {
		case ev := <-obs.Events:
			if c, ok := ev.Event.(*ToolCallConfirmationEvent); ok {
				prompts[c.ToolCall.ID] = c
			}
		default:
		}
		return len(prompts) == 2
	}, 2*time.Second, 5*time.Millisecond)

	p1 := prompts["cc1"]
	p2 := prompts["cc2"]

	// Cancel only the first request.
	cancel1()
	r1 := <-res1
	assert.Equal(t, harness.Cancelled, r1.dec)
	assert.ErrorIs(t, r1.err, context.Canceled)

	// Sibling interaction p2 and session attention must still be active!
	require.Eventually(t, func() bool {
		var stillPending bool
		_ = d.ownerCall(t.Context(), func() error {
			_, hasP1 := d.interactions[p1.RequestID]
			_, hasP2 := d.interactions[p2.RequestID]
			stillPending = !hasP1 && hasP2
			return nil
		})
		return stillPending
	}, 2*time.Second, 5*time.Millisecond)

	// Now approve sibling p2.
	require.NoError(t, h.Respond(t.Context(), InteractionResponse{
		InteractionID: p2.RequestID,
		Kind:          InteractionConfirmation,
		Resume:        ResumeApprove(),
	}))
	r2 := <-res2
	require.NoError(t, r2.err)
	assert.Equal(t, harness.AllowOnce, r2.dec)
}
