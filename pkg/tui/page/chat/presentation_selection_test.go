package chat

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/components/messages"
	msgtypes "github.com/docker/docker-agent/pkg/tui/messages"
)

type selectionMessages struct {
	messages.Model

	clears int
	blurs  int
}

func (m *selectionMessages) ClearPresentationSelection() { m.clears++ }
func (m *selectionMessages) Blur() tea.Cmd               { m.blurs++; return nil }

func TestPresentationSelectionClearsOnlyTranscriptCapability(t *testing.T) {
	p := newLayoutTestPage(t, msgtypes.SidebarRight)
	tracked := &selectionMessages{Model: p.messages}
	p.messages = tracked
	p.SetSize(160, 40)
	layout := p.appliedLayout
	settings := p.GetSidebarSettings()
	p.ClearPresentationSelection()
	require.Equal(t, 1, tracked.clears)
	require.Zero(t, tracked.blurs)
	require.Equal(t, layout, p.appliedLayout)
	require.Equal(t, settings, p.GetSidebarSettings())
}

func TestCompactSidebarShellUsesAtMostTwoRows(t *testing.T) {
	for _, position := range []msgtypes.SidebarPosition{msgtypes.SidebarTop, msgtypes.SidebarBottom} {
		p := newLayoutTestPage(t, position)
		for _, width := range []int{20, 80, 160} {
			p.SetSize(width, 24)
			shell := p.MeasureSplitShell(width, 24)
			gap := 0
			if position == msgtypes.SidebarTop {
				gap = 1
			}
			require.LessOrEqual(t, shell.Sidebar.Height, 2)
			require.GreaterOrEqual(t, shell.TranscriptArea.Height, 22-gap)
			require.Equal(t, 24, shell.Sidebar.Height+gap+shell.TranscriptArea.Height)
			if position == msgtypes.SidebarTop {
				require.Equal(t, shell.Sidebar.Height+1, shell.TranscriptArea.Y)
			}
		}
	}
}

func TestSplitSidebarGestureChangesOnlyOwningSession(t *testing.T) {
	first := newLayoutTestPage(t, msgtypes.SidebarRight)
	second := newLayoutTestPage(t, msgtypes.SidebarRight)
	first.SetSidebarSettings(SidebarSettings{PreferredWidth: 35})
	second.SetSidebarSettings(SidebarSettings{Collapsed: true, PreferredWidth: 55})
	for _, page := range []*chatPage{first, second} {
		page.SetSize(160, 40)
		shell := page.MeasureSplitShell(160, 40)
		page.SetSplitPresentation(&SplitPresentationGeometry{Transcript: shell.TranscriptArea, Shell: shell, ShowSidebar: true})
	}
	firstShell := first.MeasureSplitShell(160, 40)
	require.NotEqual(t, firstShell, second.MeasureSplitShell(160, 40))
	second.sidebarDragStartX, second.sidebarDragStartWidth = 100, 35
	second.handleSidebarResize(90)
	require.Equal(t, SidebarSettings{PreferredWidth: 45}, second.GetSidebarSettings())
	second.SetSplitPresentation(nil)
	require.Equal(t, SidebarSettings{PreferredWidth: 45}, second.GetSidebarSettings())
	require.Equal(t, firstShell, first.MeasureSplitShell(160, 40))
	require.Equal(t, SidebarSettings{PreferredWidth: 35}, first.GetSidebarSettings())
}
