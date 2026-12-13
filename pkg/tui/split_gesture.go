package tui

import (
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/styles"
	"github.com/docker/docker-agent/pkg/tui/widgets/key"
)

type panePointerTransaction struct {
	source                                  string
	sourcePane                              string
	sourceGeneration                        uint64
	startX, startY                          int
	layout                                  splitLayout
	order                                   []string
	bounds                                  splitRect
	geometry                                splitGeometry
	active, reorder                         bool
	focusedSource                           bool
	fromPane                                bool
	target                                  string
	targetPane                              string
	insertIndex                             int
	edge                                    splitEdge
	preview                                 splitRect
	divider                                 *splitDivider
	position                                int
	keyboard                                bool
	ghostX, ghostY                          int
	ghostLabel                              string
	ghostGrabOffset                         int
	base                                    string
	baseTheme, baseSidebar, baseAgentColors uint64
	baseFocus                               string
	baseBounds                              splitRect
	baseWidth, baseHeight                   int
	baseFrame                               string
	baseStatuses                            map[string]runtime.SessionStatus
	baseDimInactive                         bool
	baseInactivePaneDim                     float64
	baseGenerations                         map[string]paneGenerations
}

func (m *appModel) paneOrder() []string {
	var ids []string
	if m.supervisor != nil {
		tabs, _ := m.supervisor.GetTabs()
		for _, tab := range tabs {
			ids = append(ids, tab.SessionID)
		}
	}
	return ids
}

func (m *appModel) cancelPaneGesture() {
	if m.hostedLoad != nil {
		m.hostedLoad.cancel()
		m.hostedLoad = nil
	}
	m.cancelPaneGeometry()
}

// cancelPaneGeometry retires interactions whose targets depend on the layout.
// Hosted session restoration has no geometry dependency and survives resizing.
func (m *appModel) cancelPaneGeometry() {
	m.panePicker = nil
	m.cancelPaneSource()
	m.cancelPaneCatalog()
	if m.paneHydration != nil {
		m.paneHydration.cancel()
		m.paneHydration = nil
		m.viewCacheValid = false
	}
	if m.paneGesture == nil {
		return
	}
	// Neither layout nor supervisor order changes during previews.
	sourcePane := m.paneGesture.sourcePane
	m.paneGesture = nil
	if m.tabBar != nil {
		m.tabBar.CancelPointer()
	}
	if sourcePane != "" {
		if tb := m.paneTabBar(sourcePane); tb != nil && tb != m.tabBar {
			tb.CancelPointer()
		}
	}
	m.viewCacheValid = false
}

// A focused drag may outlive a hidden neighbor closing, but never a reorder,
// new tab, source removal, or removal of another visible leaf.
func (m *appModel) paneGestureOrderValid(order []string) bool {
	g := m.paneGesture
	if g == nil {
		return false
	}
	if slices.Equal(g.order, order) {
		return true
	}
	if !g.focusedSource || g.reorder || !slices.Contains(order, g.source) {
		return false
	}
	remaining := make([]string, 0, len(g.order))
	for _, id := range g.order {
		if slices.Contains(order, id) {
			remaining = append(remaining, id)
		} else if g.layout.Contains(id) {
			return false
		}
	}
	return slices.Equal(remaining, order)
}

func (m *appModel) validPaneGesture() bool {
	g := m.paneGesture
	if g == nil {
		return false
	}
	if m.dialogMgr.Open() || m.leanMode || !m.paneGestureOrderValid(m.paneOrder()) {
		return false
	}
	if g.source != "" {
		generation, exists := m.supervisor.RouteGeneration(g.source)
		if !exists || generation != g.sourceGeneration {
			return false
		}
	}
	_, bounds, ok := m.measurePanes()
	return ok && bounds == g.bounds && m.paneLayout().root == g.layout.root
}

func (m *appModel) beginPaneGesture(msg tea.MouseClickMsg) bool {
	if m.leanMode || m.dialogMgr.Open() || msg.Button != tea.MouseLeft {
		return false
	}
	_, bounds, supported := m.measurePanes()
	if !supported {
		return false
	}
	if len(m.paneDocks) > 0 {
		for _, id := range m.paneLayout().Sessions() {
			d, ok := m.paneDocks[id]
			if !ok || msg.Y < d.rows.tabsTop || msg.Y >= d.rows.editorTop || msg.X < d.tabOrigin() || msg.X >= d.tabOrigin()+d.tabWidth() {
				continue
			}
			tb := m.paneTabBar(id)
			source, hit := tb.TabBodyAt(msg.X-d.tabOrigin(), msg.Y-d.rows.tabsTop)
			if !hit || m.supervisor == nil || m.supervisor.GetRunner(source) == nil {
				return false
			}
			m.panes = m.paneLayout()
			generation, _ := m.supervisor.RouteGeneration(source)
			base := m.composePanes()
			m.paneGesture = &panePointerTransaction{source: source, sourcePane: id, focusedSource: source == m.paneFocus(), sourceGeneration: generation, startX: msg.X, startY: msg.Y, ghostGrabOffset: tb.DragGrabOffset(source, msg.X-d.tabOrigin()), layout: m.panes, order: m.paneOrder(), bounds: bounds, geometry: m.panes.Compute(bounds, m.paneFocus(), paneMinWidth, paneMinHeight)}
			m.cachePaneGestureBase(base)
			return true
		}
	} else if m.hitTestRegion(msg.Y) == regionTabBar {
		source, ok := m.tabBar.TabBodyAt(msg.X-m.tabOrigin(), msg.Y-m.composerLayout().tabsTop)
		if !ok || m.supervisor == nil || m.supervisor.GetRunner(source) == nil {
			return false
		}
		// Materialize the initial leaf so geometry/topology tokens are stable.
		m.panes = m.paneLayout()
		generation, _ := m.supervisor.RouteGeneration(source)
		base := m.composePanes()
		m.paneGesture = &panePointerTransaction{source: source, sourcePane: m.paneFocus(), focusedSource: source == m.paneFocus(), sourceGeneration: generation, startX: msg.X, startY: msg.Y, ghostGrabOffset: m.tabBar.DragGrabOffset(source, msg.X-m.tabOrigin()), layout: m.panes, order: m.paneOrder(), bounds: bounds, geometry: m.panes.Compute(bounds, m.paneFocus(), paneMinWidth, paneMinHeight)}
		m.cachePaneGestureBase(base)
		return true
	}
	if m.panesEnabled() && !m.paneGeometry.Compact {
		for _, id := range m.paneLayout().Sessions() {
			r := m.paneTitleRect(id)
			if inPane(r, msg.X, msg.Y) {
				m.panes = m.paneLayout()
				generation, _ := m.supervisor.RouteGeneration(id)
				base := m.composePanes()
				m.paneGesture = &panePointerTransaction{source: id, fromPane: true, sourceGeneration: generation, startX: msg.X, startY: msg.Y, ghostGrabOffset: max(0, msg.X-r.X), layout: m.panes, order: m.paneOrder(), bounds: bounds, geometry: m.paneGeometry}
				m.cachePaneGestureBase(base)
				return true
			}
		}
		for _, d := range m.paneGeometry.Dividers {
			if inPane(d.Rect, msg.X, msg.Y) {
				m.paneGesture = &panePointerTransaction{layout: m.panes, order: m.paneOrder(), bounds: bounds, geometry: m.paneGeometry, divider: &d, active: true, position: dividerPosition(d)}
				return true
			}
		}
	}
	return false
}

func (m *appModel) paneTitleRect(id string) splitRect {
	if shell, ok := m.paneShells[id]; ok {
		return m.paneAreas(paneRect(shell.TranscriptArea)).title
	}
	return m.paneAreas(m.paneGeometry.Panes[id]).title
}

func (m *appModel) paneTitleRectFor(id string, fallback splitRect) splitRect {
	if shell, ok := m.paneShells[id]; ok {
		return m.paneAreas(paneRect(shell.TranscriptArea)).title
	}
	return m.paneAreas(fallback).title
}

func dividerPosition(d splitDivider) int {
	if d.Axis == splitColumns {
		return d.Rect.X
	}
	return d.Rect.Y
}

func cellDistance(a, b int) int {
	if a > b {
		return a - b
	}
	return b - a
}

// Ratios rather than raw cell distance make the edge zones spatially stable
// in wide/short panes. Exact corner ties choose left, right, top, bottom.
func nearestPaneEdge(r splitRect, x, y int) (splitEdge, bool) {
	if !inPane(r, x, y) || r.W <= 0 || r.H <= 0 {
		return 0, false
	}
	d := []float64{float64(x-r.X) / float64(r.W), float64(r.X+r.W-1-x) / float64(r.W), float64(y-r.Y) / float64(r.H), float64(r.Y+r.H-1-y) / float64(r.H)}
	edge := 0
	for i := 1; i < len(d); i++ {
		if d[i] < d[edge] {
			edge = i
		}
	}
	return splitEdge(edge), d[edge] <= 0.25
}

func (m *appModel) paneDockDrop(x, y int) (string, int, splitRect, bool) {
	g := m.paneGesture
	if g == nil || len(m.paneDocks) == 0 {
		return "", 0, splitRect{}, false
	}
	for _, id := range g.layout.Sessions() {
		if id == g.sourcePane || (g.fromPane && id == g.source) {
			continue
		}
		d, ok := m.paneDocks[id]
		if !ok || x < d.column.X || x >= d.column.X+d.column.W || y < d.rows.bannerTop || y >= d.rows.contextBottom {
			continue
		}
		tb := m.paneTabBar(id)
		if y >= d.rows.tabsTop && y < d.rows.editorTop {
			if tb != nil {
				if idx, marker, hit := tb.InsertionAt(x-d.tabOrigin(), y-d.rows.tabsTop); hit {
					return id, idx, splitRect{X: d.tabOrigin() + marker, Y: d.rows.tabsTop, W: 1, H: 1}, true
				}
			}
			return id, len(m.paneGroupTabs(id)), splitRect{X: d.tabOrigin(), Y: d.rows.tabsTop, W: max(1, d.tabWidth()), H: max(1, d.rows.editorTop-d.rows.tabsTop)}, true
		}
		return id, len(m.paneGroupTabs(id)), splitRect{X: d.column.X, Y: d.rows.tabsTop, W: max(1, d.column.W), H: max(1, d.rows.contextBottom-d.rows.tabsTop)}, true
	}
	return "", 0, splitRect{}, false
}

func expandTranscriptPadding(t, fallback splitRect) splitRect {
	if t.W <= 0 || t.H <= 0 {
		return t
	}
	if t.X == fallback.X+styles.AppPadding {
		t.X = fallback.X
		t.W += styles.AppPadding
	}
	if t.X+t.W == fallback.X+fallback.W-styles.AppPadding {
		t.W += styles.AppPadding
	}
	return t
}

func (m *appModel) paneTranscriptRect(id string, fallback splitRect) splitRect {
	if shell, ok := m.paneShells[id]; ok {
		return expandTranscriptPadding(m.paneAreas(paneRect(shell.TranscriptArea)).transcript, fallback)
	}
	if !m.panesEnabled() && m.paneShell.TranscriptArea.Width > 0 && m.paneShell.TranscriptArea.Height > 0 {
		return expandTranscriptPadding(paneRect(m.paneShell.TranscriptArea), fallback)
	}
	return m.paneAreas(fallback).transcript
}

func (m *appModel) paneDrop(x, y int) (string, splitEdge, splitRect, bool) {
	g := m.paneGesture
	if g == nil || !inPane(g.bounds, x, y) {
		return "", 0, splitRect{}, false
	}
	for _, id := range g.layout.Sessions() {
		leaf, visible := g.geometry.Panes[id]
		if !visible {
			continue
		}
		r := m.paneTranscriptRect(id, leaf)
		edge, ok := nearestPaneEdge(r, x, y)
		if !ok {
			continue
		}
		var next splitLayout
		load := g.source
		if g.fromPane {
			next, ok = g.layout.Insert(g.source, id, edge)
		} else if g.source == id && len(m.paneGroupTabs(id)) <= 1 {
			return "", 0, splitRect{}, false
		} else {
			next, load, ok = m.paneSplitCandidateInOrder(g.layout, g.source, id, edge, g.order)
		}
		if !ok || !m.supportsPaneCandidate(next, load) {
			return "", 0, splitRect{}, false
		}
		geometry := next.Compute(g.bounds, g.source, paneMinWidth, paneMinHeight)
		if geometry.Compact {
			return "", 0, splitRect{}, false
		}
		return id, edge, geometry.Panes[g.source], true
	}
	return "", 0, splitRect{}, false
}

func (m *appModel) movePaneGesture(msg tea.MouseMotionMsg) tea.Cmd {
	if !m.validPaneGesture() {
		m.cancelPaneGesture()
		return nil
	}
	g := m.paneGesture
	if msg.X < 0 || msg.Y < 0 || msg.X >= m.width || msg.Y >= m.height {
		m.cancelPaneGesture()
		return nil
	}
	oldActive, oldReorder, oldTarget, oldTargetPane, oldInsertIndex, oldEdge, oldPreview := g.active, g.reorder, g.target, g.targetPane, g.insertIndex, g.edge, g.preview
	oldX, oldY, oldLabel := g.ghostX, g.ghostY, g.ghostLabel
	defer func() {
		if oldActive != g.active || oldReorder != g.reorder || oldTarget != g.target || oldTargetPane != g.targetPane || oldInsertIndex != g.insertIndex || oldEdge != g.edge || oldPreview != g.preview || oldX != g.ghostX || oldY != g.ghostY || oldLabel != g.ghostLabel {
			m.viewCacheValid = false
		}
	}()
	if g.divider != nil {
		position := msg.X
		if g.divider.Axis == splitRows {
			position = msg.Y
		}
		m.previewPaneDivider(position)
		return nil
	}
	if !g.active && (cellDistance(msg.X, g.startX) >= 3 || cellDistance(msg.Y, g.startY) >= 2) {
		g.active = true
	}
	if !g.active {
		return nil
	}
	m.updatePaneGhost(msg.X, msg.Y)
	sourceDock := m.paneDockFor(g.sourcePane)
	sourceTB := m.paneTabBar(g.sourcePane)
	if !g.fromPane && sourceTB != nil && msg.Y == g.startY &&
		msg.Y >= sourceDock.rows.tabsTop && msg.Y < sourceDock.rows.editorTop &&
		msg.X >= sourceDock.tabOrigin() && msg.X < sourceDock.tabOrigin()+sourceDock.tabWidth() {
		var begin tea.Cmd
		if !g.reorder {
			begin = sourceTB.ResumePointerPreview(g.source, g.ghostGrabOffset, msg.X-sourceDock.tabOrigin())
			g.reorder = true
		}
		g.target, g.targetPane, g.preview = "", "", splitRect{}
		return tea.Batch(begin, sourceTB.PreviewPointer(msg.X-sourceDock.tabOrigin()))
	}
	if g.reorder {
		if sourceTB != nil {
			sourceTB.CancelPointer()
		}
		g.reorder = false
	}
	if targetPane, index, preview, ok := m.paneDockDrop(msg.X, msg.Y); ok {
		g.target, g.targetPane, g.insertIndex, g.preview = targetPane, targetPane, index, preview
		return nil
	}
	g.targetPane = ""
	g.target, g.edge, g.preview, _ = m.paneDrop(msg.X, msg.Y)
	return nil
}

func (m *appModel) previewPaneDivider(position int) {
	g := m.paneGesture
	if position == dividerPosition(*g.divider) {
		g.preview, g.position = g.divider.Rect, position
		m.viewCacheValid = false
		return
	}
	next, ok := g.layout.Resize(g.divider.ID, position, g.bounds, paneMinWidth, paneMinHeight)
	if !ok {
		return
	}
	for _, d := range next.Compute(g.bounds, m.paneFocus(), paneMinWidth, paneMinHeight).Dividers {
		if d.ID == g.divider.ID {
			g.preview, g.position = d.Rect, dividerPosition(d)
		}
	}
	m.viewCacheValid = false
}

func (m *appModel) releasePaneGesture(msg tea.MouseReleaseMsg) tea.Cmd {
	if !m.validPaneGesture() {
		m.cancelPaneGesture()
		return nil
	}
	g := m.paneGesture
	if msg.Button != tea.MouseLeft {
		m.cancelPaneGesture()
		return nil
	}
	if g.divider != nil {
		if !inPane(g.bounds, msg.X, msg.Y) {
			m.cancelPaneGesture()
			return nil
		}
		position := msg.X
		if g.divider.Axis == splitRows {
			position = msg.Y
		}
		return m.commitPaneDivider(position)
	}
	sourceDock := m.paneDockFor(g.sourcePane)
	sourceTB := m.paneTabBar(g.sourcePane)
	if !g.active {
		var source string
		var hit bool
		if g.fromPane {
			source, hit = g.source, inPane(m.paneTitleRectFor(g.source, g.geometry.Panes[g.source]), msg.X, msg.Y)
		} else if sourceTB != nil {
			source, hit = sourceTB.TabBodyAt(msg.X-sourceDock.tabOrigin(), msg.Y-sourceDock.rows.tabsTop)
		}
		m.cancelPaneGesture()
		if hit {
			_, cmd := m.handleSwitchTab(source)
			return cmd
		}
		return nil
	}
	if targetPane, index, _, ok := m.paneDockDrop(msg.X, msg.Y); ok {
		source := g.source
		m.cancelPaneGesture()
		return m.movePaneTab(source, targetPane, index)
	}
	if g.reorder && sourceTB != nil &&
		msg.Y >= sourceDock.rows.tabsTop && msg.Y < sourceDock.rows.editorTop &&
		msg.X >= sourceDock.tabOrigin() && msg.X < sourceDock.tabOrigin()+sourceDock.tabWidth() {
		// Capture the command before ending the root transaction. The tabbar
		// emits precisely one reorder message and never mutates supervisor order.
		cmd := sourceTB.CommitPointer(msg.X - sourceDock.tabOrigin())
		m.paneGesture = nil
		return cmd
	}
	target, edge, _, ok := m.paneDrop(msg.X, msg.Y)
	m.cancelPaneGesture()
	if ok {
		return m.splitPaneInOrder(g.source, target, edge, g.order)
	}
	return nil
}

func (m *appModel) commitPaneDivider(position int) tea.Cmd {
	g := m.paneGesture
	next, ok := g.layout.Resize(g.divider.ID, position, g.bounds, paneMinWidth, paneMinHeight)
	m.cancelPaneGesture()
	if !ok {
		return nil
	}
	m.commitPaneWorkspace(next)
	return m.resizeAll()
}

func (m *appModel) paneGestureLayer() *lipgloss.Layer {
	if m.dialogMgr.Open() || m.paneGesture == nil {
		return nil
	}
	r := m.paneGesture.preview
	if r.W <= 0 || r.H <= 0 {
		return nil
	}
	// Static source rectangle: no page SetSize/View and no history reflow.
	text := strings.Repeat("░", r.W)
	if m.paneGesture.divider != nil {
		text = strings.Repeat("┃", r.W)
	}
	rows := make([]string, r.H)
	for i := range rows {
		rows[i] = text
	}
	return lipgloss.NewLayer(styles.MutedStyle.Render(strings.Join(rows, "\n"))).X(r.X).Y(r.Y)
}

// Keyboard resize owns only its own keys; everything else (ctrl+c, tab, ...)
// falls through to the normal routing so the user is never trapped.
var (
	paneResizeCancel = core.UIKeys.Cancel
	paneResizeCommit = core.UIKeys.Confirm
)

func (m *appModel) handlePaneGestureKey(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	if (m.paneHydration != nil || m.paneSource != nil || m.paneCatalogRequest != nil || m.hostedLoad != nil) && key.Matches(msg, paneResizeCancel) {
		m.cancelPaneGesture()
		return nil, true
	}
	g := m.paneGesture
	if g == nil {
		return nil, false
	}
	if key.Matches(msg, paneResizeCancel) {
		m.cancelPaneGesture()
		return nil, true
	}
	if !g.keyboard {
		return nil, false
	}
	switch {
	case key.Matches(msg, paneResizeCommit):
		return m.commitPaneDivider(g.position), true
	case key.Matches(msg, core.UIKeys.Left, core.UIKeys.Up):
		m.previewPaneDivider(g.position - 1)
	case key.Matches(msg, core.UIKeys.Right, core.UIKeys.Down):
		m.previewPaneDivider(g.position + 1)
	default:
		return nil, false
	}
	return nil, true
}

func (m *appModel) updatePaneGhost(x, y int) {
	g := m.paneGesture
	if g == nil || !g.active || g.source == "" {
		return
	}
	sourceDock := m.paneDockFor(g.sourcePane)
	sourceTB := m.paneTabBar(g.sourcePane)
	if sourceTB != nil {
		g.ghostLabel = sourceTB.DragTabView(g.source)
	}
	if g.fromPane {
		g.ghostLabel = m.paneTitle(g.source, min(g.geometry.Panes[g.source].W, m.tabWidth()))
	}
	width := min(max(1, sourceDock.tabWidth()), ansi.StringWidth(g.ghostLabel))
	if m.panesEnabled() {
		g.ghostX = max(0, min(x-g.ghostGrabOffset, m.width-width))
	} else {
		g.ghostX = sourceDock.tabOrigin() + max(0, min(x-sourceDock.tabOrigin()-g.ghostGrabOffset, sourceDock.tabWidth()-width))
	}
	g.ghostY = max(0, min(y, m.height-1))
}

func (m *appModel) paneGhostLayer() *lipgloss.Layer {
	g := m.paneGesture
	if g == nil || !g.active || g.reorder || g.divider != nil || g.ghostLabel == "" || m.dialogMgr.Open() || m.width <= 0 || m.height <= 0 {
		return nil
	}
	maxWidth := m.width
	if !m.panesEnabled() {
		maxWidth = m.tabWidth()
	}
	return lipgloss.NewLayer(ansi.Truncate(g.ghostLabel, maxWidth, "")).X(g.ghostX).Y(g.ghostY)
}

func (m *appModel) paneGestureBaseValid() bool {
	g := m.paneGesture
	if g == nil || g.base == "" || g.baseTheme != styles.ThemeGeneration() || g.baseAgentColors != styles.AgentColorGeneration() || g.baseSidebar != sidebarVisualGeneration(m.chatPage) || g.baseFocus != m.paneFocus() || g.baseBounds != m.paneBounds || g.baseWidth != m.width || g.baseHeight != m.contentHeight || g.baseFrame != m.paneActivityFrame() || g.baseDimInactive != m.dimInactivePanes || g.baseInactivePaneDim != m.inactivePaneDim || !m.paneStatusesMatch(g.baseStatuses) || len(g.baseGenerations) != len(m.paneGeometry.Panes) {
		return false
	}
	for id := range m.paneGeometry.Panes {
		if g.baseGenerations[id] != m.paneGenerations(id) {
			return false
		}
	}
	return true
}

func (m *appModel) cachePaneGestureBase(view string) {
	g := m.paneGesture
	if g == nil {
		return
	}
	g.base, g.baseTheme, g.baseSidebar = view, styles.ThemeGeneration(), sidebarVisualGeneration(m.chatPage)
	g.baseAgentColors, g.baseFocus, g.baseBounds = styles.AgentColorGeneration(), m.paneFocus(), m.paneBounds
	g.baseWidth, g.baseHeight, g.baseFrame = m.width, m.contentHeight, m.paneActivityFrame()
	g.baseDimInactive = m.dimInactivePanes
	g.baseInactivePaneDim = m.inactivePaneDim
	if m.composingPaneStatuses != nil {
		g.baseStatuses = m.composingPaneStatuses
	} else {
		g.baseStatuses = m.visiblePaneStatuses()
	}
	g.baseGenerations = make(map[string]paneGenerations, len(m.paneGeometry.Panes))
	for id := range m.paneGeometry.Panes {
		g.baseGenerations[id] = m.paneGenerations(id)
	}
}

func (m *appModel) paneActivityFrame() string {
	if !m.hasRunningPane() {
		return ""
	}
	return animation.Card.FrameAt(m.ar.Now())
}
