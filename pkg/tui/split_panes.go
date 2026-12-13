package tui

import (
	"image/color"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/app/lifecycle"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/subagent"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/agentidentity"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/page/chat"
	"github.com/docker/docker-agent/pkg/tui/rendering/retained"
	"github.com/docker/docker-agent/pkg/tui/service"
	"github.com/docker/docker-agent/pkg/tui/styles"
	"github.com/docker/docker-agent/pkg/userconfig"
)

const paneMinWidth, paneMinHeight = 24, 6

// All identities are supervisor routing IDs, never persisted session IDs.
// The tree owns presentation only; the maps remain the sole component owners.
func (m *appModel) paneFocus() string {
	if m.supervisor == nil {
		return ""
	}
	return m.supervisor.ActiveID()
}

func (m *appModel) paneLayout() splitLayout {
	if m.panes.root == nil {
		return newSplitLayout(m.paneFocus())
	}
	return m.panes
}

func (m *appModel) panePresentationEnabled() bool {
	_, supported := m.chatPage.(chat.SplitPresentation)
	return !m.leanMode && supported
}

// Pane bars belong only to an actually visible split, not its saved tree.
func (m *appModel) paneHeaderHeight() int {
	if len(m.paneGeometry.Panes) > 1 {
		return 1
	}
	return 0
}

type paneAreas struct {
	transcript, gap, title splitRect
}

// The footer stays pinned; its transparent gap never belongs to the transcript.
func (m *appModel) paneAreas(r splitRect) paneAreas {
	titleHeight := min(max(0, r.H), m.paneHeaderHeight())
	gapHeight := min(max(0, r.H-titleHeight), titleHeight)
	transcript := r
	transcript.H = max(0, r.H-titleHeight-gapHeight)
	return paneAreas{
		transcript: transcript,
		gap:        splitRect{X: r.X, Y: r.Y + transcript.H, W: r.W, H: gapHeight},
		title:      splitRect{X: r.X, Y: r.Y + transcript.H + gapHeight, W: r.W, H: titleHeight},
	}
}

func (m *appModel) panesEnabled() bool {
	return !m.leanMode && m.panes.root != nil && m.panes.root.first != nil
}

func presentationRect(r splitRect) chat.PresentationRect {
	return chat.PresentationRect{X: r.X, Y: r.Y, Width: r.W, Height: r.H}
}

func paneRect(r chat.PresentationRect) splitRect {
	return splitRect{X: r.X, Y: r.Y, W: r.Width, H: r.Height}
}

func inPane(r splitRect, x, y int) bool {
	return x >= r.X && y >= r.Y && x < r.X+r.W && y < r.Y+r.H
}

func (m *appModel) tiledPanesActive() bool {
	return m.panesEnabled() && m.panePresentationEnabled() && m.reviewSurface() == nil
}

func (m *appModel) tiledBounds() splitRect {
	totalH := max(0, m.height-m.messageBarHeight())
	inset := 0
	if !m.leanMode && totalH > 1 {
		inset = 1
	}
	return splitRect{X: 0, Y: inset, W: m.width, H: max(0, totalH-inset)}
}

func (m *appModel) measurePanes() (chat.SplitShellGeometry, splitRect, bool) {
	if !m.panePresentationEnabled() {
		return chat.SplitShellGeometry{}, splitRect{}, false
	}
	bounds := m.tiledBounds()
	shell := chat.SplitShellGeometry{TranscriptArea: presentationRect(bounds)}
	return shell, bounds, true
}

func (m *appModel) measureSinglePane() (chat.SplitShellGeometry, splitRect, bool) {
	p, ok := m.chatPage.(chat.SplitPresentation)
	if !ok || m.leanMode {
		return chat.SplitShellGeometry{}, splitRect{}, false
	}
	shell := p.MeasureSplitShell(m.width, m.mainContentHeight())
	if m.width > 0 && m.mainContentHeight() > 0 && shell.TranscriptArea.Width == 0 {
		// Degenerate terminals cannot afford app padding or a sidebar. Keep
		// the focused leaf visible in the cells that actually exist,
		// without changing the immutable layout or saved sidebar preferences.
		shell = chat.SplitShellGeometry{TranscriptArea: chat.PresentationRect{X: 0, Width: m.width, Height: m.mainContentHeight()}}
	}
	if inset := m.mainContentInset(); inset > 0 {
		shell.TranscriptArea.Y += inset
		shell.Sidebar.Y += inset
		shell.SidebarHandle.Y += inset
	}
	bounds := paneRect(shell.TranscriptArea)
	if bounds.Y == 0 {
		bounds.Y = m.mainContentInset()
		bounds.H = m.mainContentHeight()
	}
	return shell, bounds, true
}

func (m *appModel) paneVisible(id string) bool {
	if !m.panesEnabled() {
		return id == m.paneFocus()
	}
	_, ok := m.paneGeometry.Panes[id]
	return ok
}

func setPaneVisible(page chat.Page, visible bool) tea.Cmd {
	if p, ok := page.(chat.PresentationVisibility); ok {
		return p.SetPresentationVisible(visible)
	}
	return nil
}

// Validate every optional seam before touching any page. Unsupported pages
// leave the old layout intact and give actionable feedback at the entry point.
func (m *appModel) supportsPanes(layout splitLayout) bool {
	if m.leanMode {
		return false
	}
	for _, id := range layout.Sessions() {
		if _, ok := m.chatPages[id].(chat.SplitPresentation); !ok {
			return false
		}
	}
	return true
}

func translateSplitShell(g chat.SplitShellGeometry, dx, dy int) chat.SplitShellGeometry {
	g.TranscriptArea.X += dx
	g.TranscriptArea.Y += dy
	g.Sidebar.X += dx
	g.Sidebar.Y += dy
	g.SidebarHandle.X += dx
	g.SidebarHandle.Y += dy
	return g
}

func (m *appModel) resizePanes() tea.Cmd {
	var cmds []tea.Cmd
	if !m.panePresentationEnabled() {
		m.paneGeometry = splitGeometry{}
		m.paneDocks = nil
		m.paneShells = nil
		if owner, ok := m.chatPage.(interface{ SetMainContentInset(inset int) }); ok {
			owner.SetMainContentInset(m.mainContentInset())
		}
		if owner, ok := m.chatPage.(interface{ SetSidebarPresentationExtent(height int) }); ok {
			owner.SetSidebarPresentationExtent(m.sidebarContinuationHeight())
		}
		for id, page := range m.chatPages {
			if id == m.paneFocus() {
				if p, ok := page.(chat.SplitPresentation); ok {
					cmds = append(cmds, p.SetSplitPresentation(nil))
				}
			}
			if m.paneFocus() != "" {
				cmds = append(cmds, setPaneVisible(page, id == m.paneFocus()))
			}
		}
		return tea.Batch(append(cmds, m.chatPage.SetSize(m.width, m.mainContentHeight()))...)
	}
	layout := m.paneLayout()
	if !m.supportsPanes(layout) {
		return tea.Batch(cmds...)
	}
	if m.tiledPanesActive() {
		bounds := m.tiledBounds()
		geometry := layout.Compute(bounds, m.paneFocus(), paneMinWidth, paneMinHeight)
		if m.paneGesture != nil && (m.paneBounds != bounds || !samePaneGeometry(m.paneGeometry, geometry)) {
			m.cancelPaneGesture()
		}
		m.paneBounds, m.paneGeometry = bounds, geometry
		m.paneDocks = make(map[string]composerDock, len(geometry.Panes))
		m.paneShells = make(map[string]chat.SplitShellGeometry, len(geometry.Panes))
		for id, page := range m.chatPages {
			r, visible := geometry.Panes[id]
			cmds = append(cmds, setPaneVisible(page, visible), chat.SetSidebarPresentationActive(page, visible))
			if !visible {
				continue
			}
			p := page.(chat.SplitPresentation)
			prelimLocal := p.MeasureSplitShell(r.W, r.H)
			if r.W > 0 && r.H > 0 && prelimLocal.TranscriptArea.Width == 0 {
				prelimLocal = chat.SplitShellGeometry{
					TranscriptArea: chat.PresentationRect{Width: r.W, Height: r.H},
				}
			}
			prelimShell := translateSplitShell(prelimLocal, r.X, r.Y)
			dock, dockCmd := m.sizePaneDock(id, r, prelimShell)
			cmds = append(cmds, dockCmd)
			contentH := max(0, r.H-dock.height())
			finalLocal := p.MeasureSplitShell(r.W, contentH)
			if r.W > 0 && contentH > 0 && finalLocal.TranscriptArea.Width == 0 {
				finalLocal = chat.SplitShellGeometry{
					TranscriptArea: chat.PresentationRect{Width: r.W, Height: contentH},
				}
			}
			finalShell := translateSplitShell(finalLocal, r.X, r.Y)
			sidebarExtent := 0
			if m.layoutSettings.AlignInputWithMessages && finalShell.SidebarHandle.Height > 1 {
				endY := r.Y + r.H
				if finalShell.Sidebar.Width > 0 {
					finalShell.Sidebar.Height = max(finalShell.Sidebar.Height, endY-finalShell.Sidebar.Y)
				}
				if finalShell.SidebarHandle.Width > 0 {
					finalShell.SidebarHandle.Height = max(finalShell.SidebarHandle.Height, endY-finalShell.SidebarHandle.Y)
				}
				sidebarExtent = r.H
			}
			if owner, ok := page.(interface{ SetMainContentInset(inset int) }); ok {
				owner.SetMainContentInset(0)
			}
			if owner, ok := page.(interface{ SetSidebarPresentationExtent(height int) }); ok {
				owner.SetSidebarPresentationExtent(sidebarExtent)
			}
			transcript := m.paneAreas(paneRect(finalShell.TranscriptArea)).transcript
			m.paneDocks[id] = dock
			m.paneShells[id] = finalShell
			cmds = append(cmds, page.SetSize(r.W, contentH), p.SetSplitPresentation(&chat.SplitPresentationGeometry{
				Transcript: presentationRect(transcript), Shell: finalShell, ShowSidebar: true,
			}))
		}
		m.paneShell = m.paneShells[m.paneFocus()]
		return tea.Batch(cmds...)
	}
	m.paneDocks = nil
	m.paneShells = nil
	shell, bounds, ok := m.measureSinglePane()
	if !ok {
		return tea.Batch(cmds...)
	}
	geometry := newSplitLayout(m.paneFocus()).Compute(bounds, m.paneFocus(), paneMinWidth, paneMinHeight)
	if m.layoutSettings.AlignInputWithMessages && shell.SidebarHandle.Height > 1 {
		endY := m.footerTop()
		if shell.Sidebar.Width > 0 {
			shell.Sidebar.Height = max(shell.Sidebar.Height, endY-shell.Sidebar.Y)
		}
		if shell.SidebarHandle.Width > 0 {
			shell.SidebarHandle.Height = max(shell.SidebarHandle.Height, endY-shell.SidebarHandle.Y)
		}
	}
	if m.paneGesture != nil && (m.paneBounds != bounds || !samePaneGeometry(m.paneGeometry, geometry)) {
		m.cancelPaneGesture()
	}
	m.paneBounds, m.paneShell, m.paneGeometry = bounds, shell, geometry
	if owner, ok := m.chatPage.(interface{ SetMainContentInset(inset int) }); ok {
		owner.SetMainContentInset(m.mainContentInset())
	}
	if owner, ok := m.chatPage.(interface{ SetSidebarPresentationExtent(height int) }); ok {
		owner.SetSidebarPresentationExtent(m.sidebarContinuationHeight())
	}
	for id, page := range m.chatPages {
		if owner, ok := page.(interface{ SetMainContentInset(inset int) }); ok {
			owner.SetMainContentInset(m.mainContentInset())
		}
		if owner, ok := page.(interface{ SetSidebarPresentationExtent(height int) }); ok {
			owner.SetSidebarPresentationExtent(m.sidebarContinuationHeight())
		}
		r, visible := geometry.Panes[id]
		cmds = append(cmds, setPaneVisible(page, visible), chat.SetSidebarPresentationActive(page, visible && id == m.paneFocus()))
		if !visible {
			continue
		}
		transcript := m.paneAreas(r).transcript
		cmds = append(cmds, page.SetSize(m.width, m.mainContentHeight()), page.(chat.SplitPresentation).SetSplitPresentation(&chat.SplitPresentationGeometry{
			Transcript: presentationRect(transcript), Shell: shell, ShowSidebar: id == m.paneFocus(),
		}))
	}
	return tea.Batch(cmds...)
}

func samePaneGeometry(a, b splitGeometry) bool {
	if a.Compact != b.Compact || len(a.Panes) != len(b.Panes) {
		return false
	}
	for id, r := range a.Panes {
		if b.Panes[id] != r {
			return false
		}
	}
	return true
}

// paneSplitCandidate is pure presentation planning. A self-edge drop leaves
// the next hidden tab in the vacated leaf; already-visible leaves are never
// duplicated or displaced. No page initialization or store access occurs here.
func (m *appModel) paneSplitCandidate(current splitLayout, source, target string, edge splitEdge) (splitLayout, string, bool) {
	return m.paneSplitCandidateInOrder(current, source, target, edge, m.paneOrder())
}

func (m *appModel) paneSplitCandidateInOrder(current splitLayout, source, target string, edge splitEdge, order []string) (splitLayout, string, bool) {
	load := source
	findReplacement := func(candidates []string) string {
		start := -1
		for i, id := range candidates {
			if id == source {
				start = i
				break
			}
		}
		if start < 0 {
			return ""
		}
		eligible := func(id string) bool {
			return id != source && !current.Contains(id) && m.supervisor.GetRunner(id) != nil && slices.Contains(order, id)
		}
		for i := start + 1; i < len(candidates); i++ {
			if eligible(candidates[i]) {
				return candidates[i]
			}
		}
		for i := start - 1; i >= 0; i-- {
			if eligible(candidates[i]) {
				return candidates[i]
			}
		}
		return ""
	}
	if source == target {
		if !current.Contains(source) {
			return current, "", false
		}
		candidates := m.paneGroupTabs(source)
		replacement := findReplacement(candidates)
		if replacement == "" {
			return current, "", false
		}
		// Replacing one leaf before inserting preserves every ancestor ratio.
		var ok bool
		current, ok = current.Replace(source, replacement)
		if !ok {
			return current, "", false
		}
		target, load = replacement, replacement
	} else if current.Contains(source) {
		// A group with hidden tabs splits its selected tab beside another pane
		// without taking its hidden tabs with it.
		if groupTabs := m.paneGroupTabs(source); len(groupTabs) > 1 {
			if replacement := findReplacement(groupTabs); replacement != "" {
				var ok bool
				current, ok = current.Replace(source, replacement)
				if !ok {
					return current, "", false
				}
				load = replacement
			}
		}
	}
	next, ok := current.Insert(source, target, edge)
	return next, load, ok
}

func (m *appModel) splitPane(source, target string, edge splitEdge) tea.Cmd {
	return m.splitPaneInOrder(source, target, edge, m.paneOrder())
}

func (m *appModel) splitPaneInOrder(source, target string, edge splitEdge, order []string) tea.Cmd {
	layout, load, ok := m.paneSplitCandidateInOrder(m.paneLayout(), source, target, edge, order)
	if !ok {
		return notification.ErrorCmd("Choose a different session and a pane edge")
	}
	if !m.supportsPaneCandidate(layout, load) {
		return notification.ErrorCmd("Panes unavailable: this session does not support split presentation")
	}
	_, bounds, ok := m.measurePanes()
	if !ok || layout.Compute(bounds, source, paneMinWidth, paneMinHeight).Compact {
		return notification.ErrorCmd("Not enough room: panes require at least 24 columns × 6 rows each")
	}
	if m.chatPages[load] == nil || m.pendingRestores[load] != "" {
		return m.beginPaneHydration(load, source, target, edge, layout, bounds)
	}
	m.cancelPaneGesture()
	m.commitPaneSplit(layout, source)
	m.viewCacheValid = false
	_, cmd := m.handleSwitchTab(source)
	return cmd
}

func (m *appModel) removePane(id string) tea.Cmd {
	layout, ok := m.paneLayout().Remove(id)
	if !ok {
		return nil
	}
	m.cancelPaneGesture()
	m.hidePaneWorkspace(layout)
	m.viewCacheValid = false
	if id == m.paneFocus() {
		_, cmd := m.handleSwitchTab(layout.Sessions()[0])
		return cmd
	}
	return m.resizeAll()
}

func (m *appModel) singlePane() tea.Cmd {
	m.cancelPaneGesture()
	m.hidePaneWorkspace(newSplitLayout(m.paneFocus()))
	m.viewCacheValid = false
	return m.resizeAll()
}

// Selecting a tab only changes the selected leaf in its own group.
func (m *appModel) selectPaneTab(old, next string) {
	m.switchPaneWorkspace(old, next)
}

func (m *appModel) paneAt(x, y int) string {
	for _, id := range m.paneLayout().Sessions() {
		if inPane(m.paneGeometry.Panes[id], x, y) {
			return id
		}
	}
	return ""
}

// Pointer coordinates remain global: scrollview and message positions already
// use absolute terminal cells. Wheels never change keyboard focus.
func (m *appModel) forwardPanePointer(msg tea.Msg, x, y int, focus bool) (tea.Model, tea.Cmd) {
	_, motion := msg.(tea.MouseMotionMsg)
	if !m.panesEnabled() && motion &&
		(inPane(paneRect(m.paneShell.Sidebar), x, y) || inPane(paneRect(m.paneShell.SidebarHandle), x, y)) {
		cmd := m.clearVisiblePointerHoverExcept(m.paneFocus())
		model, forwarded := m.forwardChat(msg)
		return model, tea.Batch(cmd, forwarded)
	}
	id := m.paneAt(x, y)
	if id == "" {
		if motion {
			model, cmd := m.forwardChat(msg)
			return model, tea.Batch(m.clearVisiblePointerHover(), cmd)
		}
		if (!m.panesEnabled() && (inPane(paneRect(m.paneShell.Sidebar), x, y) || inPane(paneRect(m.paneShell.SidebarHandle), x, y))) || m.chatPage.IsSelecting() {
			return m.forwardChat(msg)
		}
		return m, nil
	}
	var cmds []tea.Cmd
	if motion {
		cmds = append(cmds, m.clearVisiblePointerHoverExcept(id))
	}
	shell, hasShell := m.paneShells[id]
	var inContent bool
	if hasShell {
		areas := m.paneAreas(paneRect(shell.TranscriptArea))
		inContent = inPane(areas.transcript, x, y) || inPane(paneRect(shell.Sidebar), x, y) || inPane(paneRect(shell.SidebarHandle), x, y)
		if !inContent && motion {
			chat.ClearSidebarEdgeHover(m.chatPages[id])
			cmds = append(cmds, chat.ClearSidebarHover(m.chatPages[id]))
		}
		if inPane(areas.gap, x, y) {
			return m, tea.Batch(cmds...)
		}
	} else {
		areas := m.paneAreas(m.paneGeometry.Panes[id])
		inContent = inPane(areas.transcript, x, y)
		if !inContent {
			if motion {
				cmds = append(cmds, chat.ClearSidebarHover(m.chatPages[id]))
			}
			if inPane(areas.gap, x, y) {
				return m, tea.Batch(cmds...)
			}
		}
	}
	if focus && id != m.paneFocus() {
		// Dispatch against the pane that was actually painted. Switching focus
		// can replace composer chrome and resize this transcript before the
		// press reaches it, turning a thumb press into an unrelated track hit.
		if inContent {
			updated, cmd := m.chatPages[id].Update(msg)
			page := updated.(chat.Page)
			m.chatPages[id] = page
			cmds = append(cmds, m.routePaneCmd(id, cmd))
			m.capturePaneMessagesScrollbar(id, page)
		}
		_, cmd := m.handleSwitchTab(id)
		return m, tea.Batch(append(cmds, cmd)...)
	}
	if !inContent {
		return m, tea.Batch(cmds...)
	}
	if id == m.paneFocus() {
		return m, tea.Batch(append(cmds, m.updateChatCmd(msg))...)
	}
	page, cmd := m.chatPages[id].Update(msg)
	m.chatPages[id] = page.(chat.Page)
	return m, tea.Batch(append(cmds, m.routePaneCmd(id, cmd))...)
}

func (m *appModel) tickVisiblePanes(msg animation.TickMsg) tea.Cmd {
	cmds := []tea.Cmd{m.updateChatCmd(msg)}
	for _, id := range m.panes.Sessions() {
		if id == m.paneFocus() || !m.paneVisible(id) {
			continue
		}
		page := m.chatPages[id]
		if page == nil {
			continue
		}
		updated, cmd := page.Update(msg)
		m.chatPages[id] = updated.(chat.Page)
		cmds = append(cmds, m.routePaneCmd(id, cmd))
	}
	return tea.Batch(cmds...)
}

// Retained frames cover every visible leaf, including unfocused chrome.
// Look up the existing bar without creating or mutating widgets during a cache check.
type paneGenerations struct{ transcript, sidebar, tabs uint64 }

func (m *appModel) paneGenerations(id string) paneGenerations {
	page := m.chatPages[id]
	return paneGenerations{chatVisualGeneration(page), sidebarVisualGeneration(page), tabVisualGeneration(m.existingPaneTabBar(id))}
}

func (m *appModel) visiblePaneCacheValid() bool {
	if !m.panesEnabled() {
		return true
	}
	if len(m.viewPaneGenerations) != len(m.paneGeometry.Panes) {
		return false
	}
	for id := range m.paneGeometry.Panes {
		if m.viewPaneGenerations[id] != m.paneGenerations(id) {
			return false
		}
	}
	return true
}

func (m *appModel) cachePaneGenerations() {
	if !m.panesEnabled() {
		m.viewPaneGenerations = nil
		return
	}
	m.viewPaneGenerations = make(map[string]paneGenerations, len(m.paneGeometry.Panes))
	for id := range m.paneGeometry.Panes {
		m.viewPaneGenerations[id] = m.paneGenerations(id)
	}
}

func paneClipped(content string, width, height int) string {
	if width <= 0 || height <= 0 {
		return ""
	}
	lines := strings.Split(content, "\n")
	out := make([]string, height)
	for i := range out {
		if i < len(lines) {
			out[i] = ansi.Truncate(lines[i], width, "")
		}
		out[i] += strings.Repeat(" ", max(0, width-ansi.StringWidth(out[i])))
	}
	return strings.Join(out, "\n")
}

func (m *appModel) paneTitle(id string, width int) string {
	name, nodeID := m.tabAgentIdentity(messages.TabInfo{SessionID: id})
	if name == "" {
		name = "agent"
	}
	title := "New Session"
	if state := m.sessionStates[id]; state != nil && state.SessionTitle() != "" {
		title = state.SessionTitle()
	}
	focused := id == m.paneFocus()
	background := styles.CardBg
	if focused {
		background = styles.EditorBg
	}
	// Materialize the complete authoritative styles in the adapter, including
	// future style properties. Retention starts at exact ANSI artifacts; it
	// avoids layout/paint below, not identity or caption materialization.
	activity := m.paneActivity(id)
	children := m.paneSubagentCount(id, subagent.NodeID(nodeID))
	count := ""
	if children > 0 {
		count = " (" + strconv.Itoa(children) + ")"
	}
	budget := max(0, width-1-ansi.StringWidth(activity)-ansi.StringWidth(count)-5)
	ref := lifecycle.InputReference{Kind: lifecycle.InputReferenceNode, ID: nodeID, Name: name, Agent: name, DisplayID: paneDisplayNodeID(nodeID)}
	identity := agentidentity.Label(ref, budget) + styles.MutedStyle.Render(count)
	caption := styles.MutedStyle.Render(" · " + title)
	entry := m.paneTitleCache[id]
	label := entry.layout.Render(paneTitleLayoutInput{identity: identity, activity: activity, title: caption, width: width}, drawPaneTitleLayout)
	in := paneTitlePaintInput{
		content: label, foreground: snapshotPaneColor(styles.TextPrimary), background: snapshotPaneColor(background),
		dimmed: m.dimInactivePanes && m.panesEnabled() && !focused,
		alpha:  m.inactivePaneAlpha(),
	}
	if in.dimmed {
		in.fade = styles.NewFadeContext()
	}
	heading := entry.paint.Render(in, drawPaneTitlePaint)
	if m.paneTitleCache == nil {
		m.paneTitleCache = make(map[string]paneTitleEntry)
	}
	m.paneTitleCache[id] = entry
	return heading
}

// Count direct subagents in every state, not open views or recursive descendants.
func (m *appModel) paneSubagentCount(id string, nodeID subagent.NodeID) int {
	if m.supervisor == nil {
		return 0
	}
	runner := m.supervisor.GetRunner(id)
	if runner == nil || runner.App == nil {
		return 0
	}
	count, _ := runner.App.SubagentChildCount(nodeID)
	return count
}

// hasRunningPane reports an animated activity glyph in an actually drawn
// pane header, not merely a running session in the saved layout.
func (m *appModel) hasRunningPane() bool {
	if !m.panePresentationEnabled() || m.paneHeaderHeight() == 0 {
		return false
	}
	for id := range m.paneGeometry.Panes {
		if _, ok := m.chatPages[id].(chat.SplitPresentation); !ok {
			continue
		}
		if m.paneActivityKind(id) == paneActivityRunning {
			return true
		}
	}
	return false
}

type paneActivityKind uint8

const (
	paneActivityOutcome paneActivityKind = iota
	paneActivityStopped
	paneActivityReadOnly
	paneActivityDormant
	paneActivityPaused
	paneActivityPausing
	paneActivityAttention
	paneActivityRunning
	paneActivityPending
	paneActivityDescendantRunning
)

// paneActivityKind shares the precedence of static activity labels and the
// running indicator with animation invalidation, without rendering labels.
func (m *appModel) paneActivityKind(id string) paneActivityKind {
	status, hasStatus := m.paneRenderStatus(id)
	return m.paneActivityKindFor(id, status, hasStatus)
}

func (m *appModel) paneActivityKindFor(id string, status runtime.SessionStatus, hasStatus bool) paneActivityKind {
	if m.paneReadOnly(id) {
		return paneActivityReadOnly
	}
	if hasStatus && status.Stopped {
		return paneActivityStopped
	}
	if state := m.sessionStates[id]; state != nil {
		switch state.PauseState() {
		case service.PausePaused:
			return paneActivityPaused
		case service.PausePausing:
			return paneActivityPausing
		}
	}
	if hasStatus {
		if status.Paused {
			return paneActivityPaused
		}
		if status.PauseArmed {
			return paneActivityPausing
		}
		if status.Dormant {
			return paneActivityDormant
		}
	}
	for _, tab := range m.tabInfos {
		if tab.SessionID != id {
			continue
		}
		if tab.NeedsAttention {
			return paneActivityAttention
		}
		switch tab.Activity {
		case messages.TabActivityRunning:
			return paneActivityRunning
		case messages.TabActivityPending:
			return paneActivityPending
		case messages.TabActivityDescendantRunning:
			return paneActivityDescendantRunning
		}
	}
	return paneActivityOutcome
}

func (m *appModel) paneReadOnly(id string) bool {
	if m.supervisor == nil {
		return false
	}
	runner := m.supervisor.GetRunner(id)
	return runner != nil && runner.App != nil && runner.App.IsReadOnly()
}

// paneActivity reads canonical per-session state; headers never acquire leases.
func (m *appModel) paneActivity(id string) string {
	status, hasStatus := m.paneRenderStatus(id)
	return m.paneActivityForStatus(id, status, hasStatus)
}

func (m *appModel) paneActivityForStatus(id string, status runtime.SessionStatus, hasStatus bool) string {
	switch m.paneActivityKindFor(id, status, hasStatus) {
	case paneActivityStopped:
		return styles.MutedStyle.Render("· stopped")
	case paneActivityReadOnly:
		return styles.MutedStyle.Render("· read-only")
	case paneActivityDormant:
		label := "Restored · dormant · message or /resume"
		style := styles.MutedStyle
		if status.Pending > 0 {
			label += " · " + strconv.Itoa(status.Pending) + " inputs queued"
			style = styles.WarningStyle
		}
		return style.Render(label)
	case paneActivityPaused:
		return styles.WarningStyle.Render("⏸ paused")
	case paneActivityPausing:
		return styles.WarningStyle.Render("⏸ pausing")
	case paneActivityAttention:
		return styles.WarningStyle.Render("! attention")
	case paneActivityRunning:
		return styles.SpinnerDotsHighlightStyle.Render(animation.Card.FrameAt(m.ar.Now()) + " running")
	case paneActivityPending:
		return styles.MutedStyle.Render("· pending")
	case paneActivityDescendantRunning:
		return styles.MutedStyle.Render("◇")
	}
	if runner := m.supervisor.GetRunner(id); runner != nil && runner.App != nil && runner.App.Session() != nil {
		switch m.paneOutcomes[runner.App.Session().ID] {
		case runtime.TurnCompleted:
			return styles.SuccessStyle.Render("✓ done")
		case runtime.TurnCanceled:
			return styles.MutedStyle.Render("· canceled")
		case runtime.TurnFailed:
			return styles.ErrorStyle.Render("! failed")
		}
	}
	return styles.MutedStyle.Render("· idle")
}

// inactivePaneContrast is the default foreground weight of inactive content:
// each semantic color keeps this fraction of its distance from the active theme
// background. The live weight is 1 - the user's inactive_pane_dim setting.
const inactivePaneContrast = 1 - userconfig.DefaultInactivePaneDim

// inactivePaneAlpha is the foreground weight for the configured fade amount.
func (m *appModel) inactivePaneAlpha() float64 {
	return 1 - userconfig.NormalizeInactivePaneDim(m.inactivePaneDim)
}

type paneDimInput struct {
	content string
	fade    styles.FadeContext
	alpha   float64
}

type paneDimEntry struct {
	slot  retained.Slot[paneDimInput]
	theme uint64 // Diagnostic only; resolved fade values are the retained input.
}

func drawPaneDim(in paneDimInput) string {
	lines := strings.Split(in.content, "\n")
	for i, line := range lines {
		lines[i] = styles.FadeLineCtx(line, in.alpha, &in.fade)
	}
	return strings.Join(lines, "\n")
}

func (m *appModel) paneTranscript(id, content string) string {
	if !m.dimInactivePanes || !m.panesEnabled() || id == m.paneFocus() {
		return content
	}
	if m.paneDimCache == nil {
		m.paneDimCache = make(map[string]paneDimEntry)
	}
	// Cache only the current bounded viewport, never transcript histories.
	entry := m.paneDimCache[id]
	rendered := entry.slot.Render(paneDimInput{content: content, fade: styles.NewFadeContext(), alpha: m.inactivePaneAlpha()}, drawPaneDim)
	entry.theme = styles.ThemeGeneration()
	m.paneDimCache[id] = entry
	for cached := range m.paneDimCache {
		if !m.paneVisible(cached) {
			delete(m.paneDimCache, cached)
		}
	}
	return rendered
}

func (m *appModel) composePanes() string {
	if m.paneGestureBaseValid() {
		return m.paneGesture.base
	}
	// Pane rectangles are nonoverlapping. Assemble cell-bounded row spans
	// directly instead of allocating a full terminal cell buffer per layer.
	rows := make([][]paneRowSpan, max(0, m.contentHeight))
	used := make(map[string]bool)
	add := func(key, content string, r splitRect) {
		if r.W <= 0 || r.H <= 0 || r.X < 0 || r.X >= m.width {
			return
		}
		used[key] = true
		spans := m.paneRenderCache.prepare(key, content, min(r.W, m.width-r.X), r.H)
		for offset, span := range spans {
			y := r.Y + offset
			if y < 0 || y >= len(rows) || r.X < 0 || r.X >= m.width {
				continue
			}
			width := min(r.W, m.width-r.X)

			// Sidebar handles overlay the rightmost band cell.
			// Cut the existing span at cell boundaries before adding the handle.
			for i := range rows[y] {
				previous := &rows[y][i]
				if previous.x < r.X && previous.x+previous.width > r.X {
					previous.width = r.X - previous.x
					clipped := preparedPaneSpan(ansi.Truncate(previous.content, previous.width, ""), previous.width)
					clipped.x = previous.x
					*previous = clipped
				}
			}
			span.x, span.width = r.X, width
			rows[y] = append(rows[y], span)
		}
	}
	for _, id := range m.paneLayout().Sessions() {
		r, visible := m.paneGeometry.Panes[id]
		if !visible {
			continue
		}
		p, ok := m.chatPages[id].(chat.SplitPresentation)
		if !ok {
			continue
		}
		if m.tiledPanesActive() {
			shell := m.paneShells[id]
			areas := m.paneAreas(paneRect(shell.TranscriptArea))
			if areas.title.H > 0 {
				add("title:"+id, m.paneTitle(id, areas.title.W), areas.title)
			}
			add("transcript:"+id, m.paneTranscript(id, p.TranscriptView()), areas.transcript)
			add("sidebar:"+id, p.SidebarView(), paneRect(shell.Sidebar))
			add("sidebar-handle:"+id, p.SidebarHandleView(), paneRect(shell.SidebarHandle))
			if dock, ok := m.paneDocks[id]; ok && dock.height() > 0 {
				add("dock:"+id, m.paneDockView(id, dock), splitRect{
					X: dock.column.X,
					Y: dock.rows.bannerTop,
					W: dock.column.W,
					H: dock.height(),
				})
			}
			continue
		}
		areas := m.paneAreas(r)
		if areas.title.H > 0 {
			add("title:"+id, m.paneTitle(id, r.W), areas.title)
		}
		add("transcript:"+id, m.paneTranscript(id, p.TranscriptView()), areas.transcript)
	}
	for i, d := range m.paneGeometry.Dividers {
		glyph := strings.Repeat("─", d.Rect.W)
		if d.Axis == splitColumns {
			glyph = strings.Repeat("│\n", d.Rect.H)
		}
		add("divider:"+strconv.Itoa(i), styles.MutedStyle.Render(glyph), d.Rect)
	}
	if !m.tiledPanesActive() {
		if p, ok := m.chatPage.(chat.SplitPresentation); ok {
			add("sidebar", p.SidebarView(), paneRect(m.paneShell.Sidebar))
			add("sidebar-handle", p.SidebarHandleView(), paneRect(m.paneShell.SidebarHandle))
		}
	}
	m.paneRenderCache.retain(used)
	for id := range m.paneTitleCache {
		if !used["title:"+id] {
			delete(m.paneTitleCache, id)
		}
	}
	for id := range m.paneDimCache {
		if !used["transcript:"+id] {
			delete(m.paneDimCache, id)
		}
	}
	view := m.paneRenderCache.render(rows, m.width)
	m.cachePaneGestureBase(view)
	return view
}

// extendAlignedSidebar keeps the vertical dock alongside the composer dock
// (attachments, tabs, editor, context usage) down to the full-width footer.
func (m *appModel) extendAlignedSidebar(base string) string {
	sidebarRect, handleRect, ok := m.sidebarContinuationGeometry()
	if !ok {
		return base
	}
	page, ok := m.chatPage.(chat.SplitPresentation)
	if !ok {
		return base
	}
	endY := m.sidebarContinuationEndY()
	layers := []*lipgloss.Layer{lipgloss.NewLayer(base)}
	appendContinuation := func(content string, rect chat.PresentationRect) {
		if rect.Width <= 0 || rect.Height <= 0 || content == "" {
			return
		}
		rows := strings.Split(content, "\n")
		addRange := func(start, end int) {
			start = max(start, m.contentHeight)
			end = min(end, endY)
			if end <= start {
				return
			}
			localStart := start - rect.Y
			lines := make([]string, end-start)
			for i := range lines {
				index := localStart + i
				if index >= 0 && index < len(rows) {
					lines[i] = rows[index]
				}
			}
			layers = append(layers, lipgloss.NewLayer(strings.Join(lines, "\n")).X(rect.X).Y(start))
		}
		addRange(m.contentHeight, endY)
	}
	appendContinuation(page.SidebarView(), sidebarRect)
	appendContinuation(page.SidebarHandleView(), handleRect)
	if len(layers) == 1 {
		return base
	}
	return composeRootLayers(layers, m.width, m.height)
}

type paneRowSpan struct {
	x, width   int
	content    string
	serialized string
	prepared   bool
}

func assemblePaneRow(spans []paneRowSpan, width int) string {
	var out strings.Builder
	out.Grow(max(0, width))
	for i := 1; i < len(spans); i++ {
		for j := i; j > 0 && spans[j].x < spans[j-1].x; j-- {
			spans[j], spans[j-1] = spans[j-1], spans[j]
		}
	}
	column := 0
	for _, span := range spans {
		if span.x < column {
			continue
		}
		out.WriteString(strings.Repeat(" ", span.x-column))
		if !span.prepared {
			prepared := preparedPaneSpan(span.content, span.width)
			span.serialized = prepared.serialized
		}
		out.WriteString(span.serialized)
		column = span.x + span.width
	}
	out.WriteString(strings.Repeat(" ", max(0, width-column)))
	return out.String()
}

func renderPaneRows(rows [][]paneRowSpan, width int) string {
	var cache paneRenderCache
	return cache.render(rows, width)
}

// trimPaneDefaultPadding drops only trailing default-style space cells. Escape
// resets and OSC link boundaries are retained; colored or decorated padding is
// meaningful terminal content and must remain, even when its glyph is a space.
func trimPaneDefaultPadding(line string) string {
	if !strings.Contains(line, "\x1b") {
		return strings.TrimRight(line, " ")
	}
	parser := ansi.GetParser()
	defer ansi.PutParser(parser)
	attributes := make(map[int]bool)
	linked := false
	var state byte
	keep, offset := 0, 0
	for offset < len(line) {
		seq, width, consumed, next := ansi.DecodeSequence(line[offset:], state, parser)
		if consumed == 0 {
			return line
		}
		state = next
		payload, hyperlink := strings.CutPrefix(seq, "\x1b]8;")
		switch {
		case ansi.HasCsiPrefix(seq) && parser.Command() == 'm':
			params := parser.Params()
			if len(params) == 0 {
				clear(attributes)
			}
			for i := 0; i < len(params); i++ {
				value := params[i].Param(0)
				switch {
				case value == 0:
					clear(attributes)
				case value == 38 || value == 48 || value == 58:
					var c color.Color
					if n := ansi.ReadStyleColor(params[i:], &c); n > 0 {
						attributes[value] = true
						i += n - 1
					} else {
						// Malformed extended colors are opaque: channel values
						// must not become reset/underline/blink attributes. Keep
						// uncertain padding until a later explicit SGR reset.
						attributes[value] = true
						if params[i].HasMore() {
							for i+1 < len(params) && params[i].HasMore() {
								i++
							}
						} else {
							i = len(params)
						}
					}
				case value == 39 || value == 49 || value == 59:
					delete(attributes, value-1)
				case value >= 30 && value <= 37 || value >= 90 && value <= 97:
					attributes[38] = true
				case value >= 40 && value <= 47 || value >= 100 && value <= 107:
					attributes[48] = true
				case value == 22:
					delete(attributes, 1)
					delete(attributes, 2)
				case value >= 23 && value <= 29:
					delete(attributes, value-20)
					if value == 25 {
						delete(attributes, 6)
					}
				case value == 10:
					delete(attributes, 10)
				case value >= 11 && value <= 19:
					attributes[10] = true
				default:
					attributes[value] = true
				}
			}
		case hyperlink:
			_, url, _ := strings.Cut(payload, ";")
			url = strings.TrimSuffix(strings.TrimSuffix(url, "\x1b\\"), "\a")
			linked = url != ""
		case width > 0 && (strings.Trim(seq, " ") != "" || len(attributes) > 0 || linked):
			keep = offset + consumed
		}
		offset += consumed
	}
	if keep == len(line) {
		return line
	}
	// The suffix contains only default spaces and zero-width escape controls.
	// Remove the spaces without discarding the controls' terminal semantics.
	var out strings.Builder
	out.Grow(len(line))
	out.WriteString(line[:keep])
	state = 0
	for rest := line[keep:]; rest != ""; {
		seq, width, consumed, next := ansi.DecodeSequence(rest, state, parser)
		if consumed == 0 {
			out.WriteString(rest)
			break
		}
		if width == 0 {
			out.WriteString(seq)
		}
		state, rest = next, rest[consumed:]
	}
	return out.String()
}

// Only real five-hex tree identities are human-short IDs. Synthetic root:UUID
// identifiers and arbitrary session IDs are never truncated into fake IDs.
func paneDisplayNodeID(id string) string {
	if len(id) != 5 {
		return ""
	}
	for _, ch := range id {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') && (ch < 'A' || ch > 'F') {
			return ""
		}
	}
	return id
}

// Header semantics belong to the canonical projection, not the transcript's
// visual generation. Observe the immutable status head without snapshots or IO
// so status-only changes cannot reuse stale complete views or drag canvases.
func (m *appModel) visiblePaneStatuses() map[string]runtime.SessionStatus {
	statuses := make(map[string]runtime.SessionStatus)
	if m.supervisor == nil {
		return statuses
	}
	for _, id := range m.paneLayout().Sessions() {
		if !m.paneVisible(id) {
			continue
		}
		if runner := m.supervisor.GetRunner(id); runner != nil && runner.App != nil {
			if projection := runner.App.Presentation(); projection != nil {
				statuses[id] = projection.Status
			}
		}
	}
	return statuses
}

func (m *appModel) paneStatusesMatch(cached map[string]runtime.SessionStatus) bool {
	if m.supervisor == nil {
		return len(cached) == 0
	}
	count := 0
	for _, id := range m.paneLayout().Sessions() {
		if !m.paneVisible(id) {
			continue
		}
		if runner := m.supervisor.GetRunner(id); runner != nil && runner.App != nil {
			if projection := runner.App.Presentation(); projection != nil {
				status, exists := cached[id]
				if !exists || status != projection.Status {
					return false
				}
				count++
			}
		}
	}
	return count == len(cached)
}

func (m *appModel) paneRenderStatus(id string) (runtime.SessionStatus, bool) {
	if m.composingPaneStatuses != nil {
		status, exists := m.composingPaneStatuses[id]
		return status, exists
	}
	if m.supervisor != nil {
		if runner := m.supervisor.GetRunner(id); runner != nil && runner.App != nil {
			if projection := runner.App.Presentation(); projection != nil {
				return projection.Status, true
			}
		}
	}
	return runtime.SessionStatus{}, false
}
