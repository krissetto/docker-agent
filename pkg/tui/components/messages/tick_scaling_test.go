package messages

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/types"
)

func TestAnimationTickTracksOnlyActiveItemsInLargeTranscript(t *testing.T) {
	t.Parallel()

	m := New(animation.NewRuntime(), &service.SessionState{}).(*model)
	m.SetSize(100, 40)

	const total = 5000
	for i := range total {
		m.AddUserMessage(fmt.Sprintf("user message %d", i))
	}

	// First tick syncs tracking; with 0 animating items, tickIndices stays empty.
	tick := animation.TickMsg{}
	m.Update(tick)
	require.Empty(t, m.tickIndices)
	require.Equal(t, len(m.views), m.tickTrackedLen)

	// Add a spinner at the tail: only that 1 item should be tracked.
	m.AddLoadingMessage("working")
	m.Update(tick)
	require.Len(t, m.tickIndices, 1)
	require.Equal(t, len(m.messages)-1, m.tickIndices[0])
	require.Equal(t, types.MessageTypeLoading, m.messages[m.tickIndices[0]].Type)
}

func BenchmarkMessagesAnimationTick5k(b *testing.B) {
	m := New(animation.NewRuntime(), &service.SessionState{}).(*model)
	m.SetSize(100, 40)

	for i := range 5000 {
		m.AddUserMessage(fmt.Sprintf("user message %d", i))
	}
	m.AddLoadingMessage("working")

	tick := animation.TickMsg{}
	// Warm up tracking.
	m.Update(tick)

	b.ResetTimer()
	for range b.N {
		m.Update(tick)
	}
}

func TestSyncBackgroundOutputTracksOnlyActiveShellsInLargeTranscript(t *testing.T) {
	t.Parallel()

	m := New(animation.NewRuntime(), &service.SessionState{}).(*model)
	m.SetSize(100, 40)

	for i := range 5000 {
		m.AddUserMessage(fmt.Sprintf("user message %d", i))
	}

	// With no active background shells, syncBackgroundOutput is an O(1) no-op.
	require.False(t, m.hasAuthoritativeRunningBackground)
	require.Nil(t, m.SyncShellBackgroundOutput())
	require.Empty(t, m.backgroundRunningIndices)

	// Add a shell tool call with a running background process at the tail.
	call := tools.ToolCall{ID: "bg-call-1", Function: tools.FunctionCall{Name: "shell", Arguments: `{"cmd":"sleep 10"}`}}
	m.AddOrUpdateToolCall("root", call, tools.Tool{Name: "shell"}, types.ToolStatusCompleted)
	tail := m.messages[len(m.messages)-1]
	tail.Background = &types.ShellBackground{ProcessID: "job_bg_1"}

	proc := tools.BackgroundProcess{ID: "job_bg_1", SessionID: "owner", ToolCallID: "bg-call-1", State: tools.BackgroundProcessRunning}
	m.SetShellBackgroundProcesses("owner", []tools.BackgroundProcess{proc}, nil)

	require.True(t, m.hasAuthoritativeRunningBackground)
	require.Len(t, m.backgroundRunningIndices, 1)
	require.Equal(t, len(m.messages)-1, m.backgroundRunningIndices[0])

	// Animation tick with unchanged scrollOffset stays fast and preserves tracking.
	m.Update(animation.TickMsg{})
	require.Len(t, m.backgroundRunningIndices, 1)

	// When the background process completes, tracking clears back to O(1) idle.
	proc.State = tools.BackgroundProcessCompleted
	m.SetShellBackgroundProcesses("owner", []tools.BackgroundProcess{proc}, nil)
	require.False(t, m.hasAuthoritativeRunningBackground)
	require.Empty(t, m.backgroundRunningIndices)
}
