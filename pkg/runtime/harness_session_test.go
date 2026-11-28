package runtime

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/session"
)

func TestFreshHarnessPromptSeedsRoleLabelledHistory(t *testing.T) {
	t.Parallel()
	sess := session.New(session.WithSystemMessage("You are a coder."), session.WithUserMessage("first ask"))
	sess.AddMessage(session.NewAgentMessage("other", &chat.Message{Role: chat.MessageRoleAssistant, Content: "first answer"}))
	hidden := session.NewAgentMessage("other", &chat.Message{Role: chat.MessageRoleAssistant, Content: "display only part"})
	hidden.DisplayOnly = true
	sess.AddMessage(hidden)
	sess.AddMessage(session.UserMessage("current ask"))
	sess.AcceptPendingUserMessage("queued for later")

	prompt := acpHarnessPrompt(harnessInputMessages(sess, "", true))

	assert.True(t, strings.HasPrefix(prompt, "You are a coder."))
	assert.Contains(t, prompt, "User:\nfirst ask")
	assert.Contains(t, prompt, "Assistant:\nfirst answer")
	assert.True(t, strings.HasSuffix(prompt, "Current request:\ncurrent ask"))
	assert.NotContains(t, prompt, "display only part")
	assert.NotContains(t, prompt, "queued for later")

	// Legacy one-shot providers continue to receive just the system/user context.
	assert.NotContains(t, harnessPrompt(harnessInputMessages(sess, "", false)), "first answer")

	// A resumed conversation only receives the latest promoted user turn.
	assert.Equal(t, "current ask", acpHarnessPrompt(harnessInputMessages(sess, "ext-1", true)))
}

func TestFreshHarnessPromptBoundsHistory(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("x", harnessHistoryBudget/2)
	messages := []chat.Message{
		{Role: chat.MessageRoleUser, Content: "oldest " + big},
		{Role: chat.MessageRoleAssistant, Content: "middle " + big},
		{Role: chat.MessageRoleAssistant, Content: "newest"},
		{Role: chat.MessageRoleUser, Content: "now"},
	}
	prompt := acpHarnessPrompt(messages)
	assert.NotContains(t, prompt, "oldest")
	assert.Contains(t, prompt, "middle")
	assert.Contains(t, prompt, "earlier messages omitted")
	assert.True(t, strings.HasSuffix(prompt, "Current request:\nnow"))
}

func TestHarnessOutputDelta(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "a", harnessOutputDelta("", "a"))
	assert.Equal(t, "\nb", harnessOutputDelta("a", "a\nb"))
	assert.Empty(t, harnessOutputDelta("a\nb", "a\nb"))
	assert.Equal(t, "chunk", harnessOutputDelta("a", "chunk"))
}

func TestHarnessTurnCost(t *testing.T) {
	t.Parallel()
	f := func(v float64) *float64 { return &v }
	c, ok := harnessTurnCost(f(0.5), f(0.75))
	assert.True(t, ok)
	assert.InDelta(t, 0.25, c, 1e-9)
	_, ok = harnessTurnCost(nil, f(1))
	assert.False(t, ok, "unknown baseline is never charged as the whole cumulative cost")
	_, ok = harnessTurnCost(f(2), f(1))
	assert.False(t, ok)
}

func TestHarnessBindingKeepsLegacyKeysAndFingerprintsACP(t *testing.T) {
	t.Parallel()
	r := &LocalRuntime{}
	sess := session.New(session.WithWorkingDir(t.TempDir()))
	legacy := agent.New("root", "", agent.WithHarness(&latest.HarnessConfig{Type: "codex"}))
	assert.Equal(t, harnessSessionAttributeKey(sess, legacy), r.harnessBindingFor(t.Context(), sess, legacy, legacy.Harness()).attribute)

	cfg := &latest.HarnessConfig{Type: "acp", Command: "/bin/agent", Args: []string{"--token=secret"}}
	a := agent.New("root", "", agent.WithHarness(cfg))
	b1 := r.harnessBindingFor(t.Context(), sess, a, cfg)
	assert.NotContains(t, b1.attribute, "secret")
	assert.NotContains(t, b1.attribute, "/bin/agent")
	assert.Equal(t, sess.WorkingDir, b1.workingDir)

	other := &latest.HarnessConfig{Type: "acp", Command: "/bin/agent", Args: []string{"--token=other"}}
	assert.NotEqual(t, b1.attribute, r.harnessBindingFor(t.Context(), sess, a, other).attribute)
	moved := session.New(session.WithID(sess.ID), session.WithWorkingDir(t.TempDir()))
	assert.NotEqual(t, b1.fingerprint, r.harnessBindingFor(t.Context(), moved, a, cfg).fingerprint)
}

func TestMergeHarnessContextKeepsTurnValues(t *testing.T) {
	t.Parallel()
	type key struct{}
	turn, cancelTurn := context.WithCancel(context.WithValue(t.Context(), key{}, "identity"))
	defer cancelTurn()
	rpc, cancelRPC := context.WithCancel(t.Context())
	merged, done := mergeHarnessContext(turn, rpc)
	defer done()
	assert.Equal(t, "identity", merged.Value(key{}))
	require.NoError(t, merged.Err())
	cancelRPC()
	<-merged.Done()

	turn2, cancelTurn2 := context.WithCancel(t.Context())
	merged2, done2 := mergeHarnessContext(turn2, t.Context())
	defer done2()
	cancelTurn2()
	<-merged2.Done()
}
