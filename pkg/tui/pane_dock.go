package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/contextbar"
	"github.com/docker/docker-agent/pkg/tui/components/editor"
	"github.com/docker/docker-agent/pkg/tui/components/grip"
	"github.com/docker/docker-agent/pkg/tui/components/tabbar"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/page/chat"
	"github.com/docker/docker-agent/pkg/tui/styles"
	"github.com/docker/docker-agent/pkg/userconfig"
)

func (m *appModel) isManagedTabBar(tb *tabbar.TabBar) bool {
	if tb == nil {
		return false
	}
	for _, bar := range m.paneGroupTabBars {
		if bar == tb {
			return true
		}
	}
	return false
}

func (m *appModel) ensureRootTabBar() *tabbar.TabBar {
	if m.tabBar != nil && m.tabBar != m.rootTabBar && !m.isManagedTabBar(m.tabBar) {
		old := m.rootTabBar
		m.rootTabBar = m.tabBar
		if old != nil {
			old.StopAnimations()
			for g, bar := range m.paneGroupTabBars {
				if bar == old {
					m.paneGroupTabBars[g] = m.tabBar
				}
			}
		}
	}
	if m.rootTabBar == nil && m.tabBar != nil {
		m.rootTabBar = m.tabBar
	}
	if m.rootTabBar != nil {
		m.rootTabBar.SetLocalMode(true)
	}
	return m.rootTabBar
}

func (m *appModel) newPaneTabBar() *tabbar.TabBar {
	ar := m.ar
	if ar == nil {
		ar = animation.NewRuntime()
	}
	tb := tabbar.New(ar, userconfig.Get().GetTabTitleMaxLength())
	tb.SetCloseTabEnabled(m.focusedPanel != PanelEditor)
	tb.SetLocalMode(true)
	return tb
}

func (m *appModel) paneGroupFor(id string) *paneGroup {
	w := &m.paneWorkspaces
	if w.active != nil {
		if g := w.active.groupByRoute[id]; g != nil {
			return g
		}
		if id == "" {
			if g := w.active.focusedGroup(); g != nil {
				return g
			}
		}
	}
	if owner := w.byRoute[id]; owner != nil {
		if g := owner.groupByRoute[id]; g != nil {
			return g
		}
	}
	return nil
}

// existingPaneTabBar looks up an existing tab bar for pane id without mutating state.
func (m *appModel) existingPaneTabBar(id string) *tabbar.TabBar {
	if g := m.paneGroupFor(id); g != nil && m.paneGroupTabBars != nil {
		if tb := m.paneGroupTabBars[g]; tb != nil {
			return tb
		}
	}
	return m.rootTabBar
}

func (m *appModel) rootTabBarOwned() bool {
	return m.rootTabBar != nil && m.isManagedTabBar(m.rootTabBar)
}

// paneTabBar returns the group-owned tab bar for pane id, creating it lazily.
// When no group exists yet (pre-hydration or single-pane test harness), it falls
// back to the root tab bar.
func (m *appModel) paneTabBar(id string) *tabbar.TabBar {
	root := m.ensureRootTabBar()
	if id == "" {
		return m.tabBar
	}
	if g := m.paneGroupFor(id); g != nil {
		if m.paneGroupTabBars == nil {
			m.paneGroupTabBars = make(map[*paneGroup]*tabbar.TabBar)
		}
		if tb := m.paneGroupTabBars[g]; tb != nil {
			return tb
		}
		// First group adopts rootTabBar so there is no duplicate hidden root bar.
		if root != nil && !m.rootTabBarOwned() {
			m.paneGroupTabBars[g] = root
			return root
		}
		tb := m.newPaneTabBar()
		m.paneGroupTabBars[g] = tb
		return tb
	}
	return root
}

// paneDockFor returns the stored dock for pane id in split mode, or the root dock.
func (m *appModel) paneDockFor(id string) composerDock {
	if m.panesEnabled() && len(m.paneDocks) > 0 {
		if dock, ok := m.paneDocks[id]; ok {
			return dock
		}
	}
	return m.composerDock()
}

// syncActiveTabBar keeps m.tabBar pointing at the currently active tab bar so
// existing keyboard/mouse routing works in both single and split modes.
func (m *appModel) syncActiveTabBar() {
	root := m.ensureRootTabBar()
	if focus := m.paneFocus(); focus != "" {
		if tb := m.paneTabBar(focus); tb != nil {
			m.tabBar = tb
			return
		}
	}
	if root != nil {
		m.tabBar = root
	}
}

func (m *appModel) prunePaneTabBars(keepRoutes map[string]bool) {
	keepGroups := make(map[*paneGroup]bool)
	for _, owner := range m.paneWorkspaces.order {
		for _, g := range owner.groupByRoute {
			if g != nil {
				keepGroups[g] = true
			}
		}
	}
	for g, tb := range m.paneGroupTabBars {
		if keepGroups[g] {
			continue
		}
		if tb != nil {
			tb.StopAnimations()
		}
		delete(m.paneGroupTabBars, g)
	}
	for id := range m.paneTabFrameCaches {
		if !keepRoutes[id] {
			delete(m.paneTabFrameCaches, id)
		}
	}
	for id := range m.paneManualEditorHeights {
		if !keepRoutes[id] {
			delete(m.paneManualEditorHeights, id)
		}
	}
}

// tickPaneTabBars ticks visible pane-local tab bars (other than m.tabBar,
// which the root tick handles) and reports whether any became visually dirty.
func (m *appModel) tickPaneTabBars() (tea.Cmd, bool) {
	if !m.panesEnabled() {
		return nil, false
	}
	var cmds []tea.Cmd
	dirty := false
	seen := make(map[*tabbar.TabBar]bool)
	for _, id := range m.panes.Sessions() {
		tb := m.existingPaneTabBar(id)
		if tb == nil || tb == m.tabBar || seen[tb] {
			continue
		}
		seen[tb] = true
		if cmd := tb.Tick(); cmd != nil {
			cmds = append(cmds, cmd)
		}
		if tb.TakeVisualDirty() {
			dirty = true
		}
	}
	return tea.Batch(cmds...), dirty
}

// The focused and root bars may also belong to pane groups. Apply the saved
// preference once per bar, including groups in inactive workspaces.
func (m *appModel) setTabTitleMaxLength(limit int) tea.Cmd {
	seen := make(map[*tabbar.TabBar]bool)
	var cmds []tea.Cmd
	apply := func(tb *tabbar.TabBar) {
		if tb == nil || seen[tb] {
			return
		}
		seen[tb] = true
		cmds = append(cmds, tb.SetMaxTitleLength(limit))
	}
	apply(m.tabBar)
	apply(m.rootTabBar)
	for _, tb := range m.paneGroupTabBars {
		apply(tb)
	}
	return tea.Batch(cmds...)
}

// stopPaneTabBarAnimations stops animations on all pane-local tab bars so no
// animation subscriptions leak across teardown or mode changes.
func (m *appModel) stopPaneTabBarAnimations() {
	seen := make(map[*tabbar.TabBar]bool)
	stopOne := func(tb *tabbar.TabBar) {
		if tb == nil || tb == m.tabBar || seen[tb] {
			return
		}
		seen[tb] = true
		tb.StopAnimations()
	}
	stopOne(m.rootTabBar)
	for _, tb := range m.paneGroupTabBars {
		stopOne(tb)
	}
}

func (m *appModel) paneLocalTabs(id string, infos map[string]messages.TabInfo) ([]messages.TabInfo, int) {
	routes := m.paneGroupTabs(id)
	local := make([]messages.TabInfo, 0, len(routes))
	active := 0
	for _, route := range routes {
		info, ok := infos[route]
		if !ok {
			continue
		}
		info.FocusSessionID = ""
		info.PaneCount = 0
		info.IsActive = route == id
		if info.IsActive {
			active = len(local)
		}
		local = append(local, info)
	}
	if len(local) == 0 && len(m.tabInfos) > 0 {
		for _, info := range m.tabInfos {
			info.FocusSessionID = ""
			info.PaneCount = 0
			if info.IsActive || (id != "" && info.SessionID == id) {
				info.IsActive = true
				active = len(local)
			}
			local = append(local, info)
		}
	}
	return local, active
}

func (m *appModel) setWorkspaceTabsOnBars(infos map[string]messages.TabInfo) tea.Cmd {
	m.syncActiveTabBar()
	var cmds []tea.Cmd
	visible := make(map[*tabbar.TabBar]bool)
	updateBar := func(tb *tabbar.TabBar, id string) {
		if tb == nil || visible[tb] {
			return
		}
		visible[tb] = true
		localTabs, localActive := m.paneLocalTabs(id, infos)
		if cmd := tb.SetTabs(localTabs, localActive); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	if m.panesEnabled() {
		for _, id := range m.panes.Sessions() {
			updateBar(m.paneTabBar(id), id)
		}
	} else if m.tabBar != nil {
		updateBar(m.tabBar, m.paneFocus())
	}
	// Stop animations on any hidden bars so they never hold animation leases.
	stopHidden := func(tb *tabbar.TabBar) {
		if tb != nil && !visible[tb] {
			tb.StopAnimations()
		}
	}
	stopHidden(m.rootTabBar)
	for _, tb := range m.paneGroupTabBars {
		stopHidden(tb)
	}
	return tea.Batch(cmds...)
}

func (m *appModel) paneEditor(id string) editor.Editor {
	if id == m.paneFocus() && m.editor != nil {
		return m.editor
	}
	return m.editors[id]
}

func (m *appModel) paneTabFrameCache(id string) *shellFrameCache {
	if m.paneTabFrameCaches == nil {
		m.paneTabFrameCaches = make(map[string]*shellFrameCache)
	}
	c := m.paneTabFrameCaches[id]
	if c == nil {
		c = &shellFrameCache{}
		m.paneTabFrameCaches[id] = c
	}
	return c
}

func (m *appModel) renderPaneResizeHandle(id string, width int) string {
	if id == m.paneFocus() {
		return m.renderResizeHandle(width)
	}
	innerWidth := width - appPaddingHorizontal
	if innerWidth <= 0 {
		return ""
	}
	return lipgloss.NewStyle().Padding(0, styles.AppPadding).Render(grip.Horizontal(innerWidth, 0, false, 0))
}

func (m *appModel) paneMaxTextHeight(paneHeight, chrome int) int {
	available := max(1, paneHeight-chrome-m.editorFrame().GetVerticalFrameSize())
	return min(available, max(1, (paneHeight-6)/2-1))
}

// sizePaneDock computes the bottom-anchored composer dock for pane id within
// its full absolute leaf bounds and preliminary absolute shell geometry.
func (m *appModel) sizePaneDock(id string, bounds splitRect, shell chat.SplitShellGeometry) (composerDock, tea.Cmd) {
	column := splitRect{X: bounds.X, W: max(0, bounds.W)}
	if !m.leanMode && m.layoutSettings.AlignInputWithMessages && shell.SidebarHandle.Height > 1 && shell.TranscriptArea.Width > 0 {
		column = splitRect{X: shell.TranscriptArea.X, W: shell.TranscriptArea.Width}
	}

	var cmds []tea.Cmd
	tb := m.paneTabBar(id)
	if tb != nil {
		if cmd := tb.SetWidth(tabFrameWidth(column.W)); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}

	focused := id == m.paneFocus()
	sepH, tabsH, ctxH := 0, 0, 0
	remaining := max(0, bounds.H-1)
	if !m.leanMode {
		sepH = min(1, remaining)
		remaining -= sepH
		if tb != nil {
			tabsH = min(tb.Height(), remaining)
			remaining -= tabsH
		}
		ctxH = min(contextbar.Height, remaining)
		if focused && m.contextBar != nil {
			m.contextBar.SetWidth(max(0, column.W-2*styles.EditorHMargin))
		}
	}

	chrome := sepH + tabsH + ctxH
	editorHeight, bannerH := 0, 0
	if ed := m.paneEditor(id); ed != nil {
		if viewport, ok := ed.(editor.ViewportLayout); ok {
			viewport.SetViewportSize(max(1, column.W), max(1, bounds.H-chrome))
		}
		frame := m.editorFrame()
		innerWidth := max(1, column.W-frame.GetHorizontalFrameSize())
		maxTextHeight := m.paneMaxTextHeight(bounds.H, chrome)

		_, curOuterH := ed.GetSize()
		curInnerH := max(1, curOuterH-frame.GetVerticalFrameSize())
		if cmd := ed.SetSize(innerWidth, curInnerH); cmd != nil {
			cmds = append(cmds, cmd)
		}
		targetH := min(maxTextHeight, max(1, ed.ContentLineCount()))
		if manual := m.paneManualEditorHeights[id]; manual > 0 {
			targetH = min(maxTextHeight, manual)
		}
		if focused && m.reviewFocused() {
			targetH = 1
		}
		if targetH != curInnerH {
			if cmd := ed.SetSize(innerWidth, targetH); cmd != nil {
				cmds = append(cmds, cmd)
			}
		}
		_, editorHeight = ed.GetSize()
		if banner, ok := ed.(editor.BannerLayout); ok {
			banner.SetBannerWidth(max(1, column.W))
		}
		if banner, ok := ed.(editor.BannerHeightLimit); ok {
			banner.SetBannerMaxHeight(max(0, bounds.H-chrome-editorHeight-paneMinHeight))
		}
		bannerH = ed.BannerHeight()
	}

	bottom := bounds.Y + bounds.H
	var rows composerLayout
	rows.contextBottom = bottom
	rows.editorBottom = rows.contextBottom - ctxH
	rows.editorTop = rows.editorBottom - editorHeight
	rows.tabsTop = rows.editorTop - tabsH
	rows.separatorTop = rows.tabsTop - sepH
	rows.bannerTop = rows.separatorTop - bannerH

	return composerDock{column: column, rows: rows}, tea.Batch(cmds...)
}

// paneDockView renders pane id's composer dock using its sized geometry.
func (m *appModel) paneDockView(id string, dock composerDock) string {
	w, g := dock.column.W, dock.rows
	if w <= 0 || dock.height() <= 0 {
		return ""
	}
	ed := m.paneEditor(id)
	tb := m.paneTabBar(id)

	var rows []string
	appendRows := func(content string, height int) {
		if height > 0 {
			rows = append(rows, paneClipped(content, w, height))
		}
	}
	if ed != nil && g.separatorTop > g.bannerTop {
		appendRows(ed.BannerView(max(1, w)), g.separatorTop-g.bannerTop)
	}
	if g.separatorTop < g.tabsTop {
		appendRows(m.renderPaneResizeHandle(id, w), g.tabsTop-g.separatorTop)
	}
	if tabsH := g.editorTop - g.tabsTop; tabsH > 0 && tb != nil {
		tabBarView := tb.View()
		framed := m.paneTabFrameCache(id).render(tabBarView, w, tabsH, func() string {
			clipped := paneClipped(tabBarView, tabFrameWidth(w), tabsH)
			return paneClipped(lipgloss.NewStyle().Padding(0, styles.EditorStyle.GetMarginRight(), 0, tabFrameOrigin()).Render(clipped), w, tabsH)
		})
		appendRows(framed, tabsH)
	}
	if ed != nil && g.editorBottom > g.editorTop {
		appendRows(ed.View(), g.editorBottom-g.editorTop)
	}
	if ctxH := g.contextBottom - g.editorBottom; ctxH > 0 {
		var raw string
		if id == m.paneFocus() && m.contextBar != nil {
			raw = m.contextBar.View()
		} else {
			var used, limit int64
			if runner := m.supervisor.GetRunner(id); runner != nil && runner.App != nil && runner.App.Session() != nil && m.sessionStates[id] != nil {
				sid, agent := runner.App.Session().ID, m.sessionStates[id].CurrentAgentName()
				if m.contextUsageReady[sid][agent] {
					usage := m.contextUsage[sid][agent]
					used, limit = usage.ContextLength, usage.ContextLimit
				}
			}
			raw = contextbar.Snapshot(max(0, w-2*styles.EditorHMargin), used, limit)
		}
		appendRows(lipgloss.NewStyle().Padding(0, styles.EditorHMargin).Render(raw), ctxH)
	}

	return strings.Join(rows, "\n")
}

func (m *appModel) hasTabOverlay() bool {
	if len(m.paneDocks) == 0 {
		return m.tabBar.HasFloatingOverlay()
	}
	for id := range m.paneDocks {
		if bar := m.existingPaneTabBar(id); bar != nil && bar.HasFloatingOverlay() {
			return true
		}
	}
	return false
}

func (m *appModel) appendTabOverlays(layers []*lipgloss.Layer) []*lipgloss.Layer {
	add := func(bar *tabbar.TabBar, d composerDock) {
		if bar != nil && bar.HasFloatingOverlay() {
			if drag := bar.GetDragLayerInfo(d.tabWidth(), d.rows.tabsTop); drag != nil {
				layers = append(layers, lipgloss.NewLayer(drag.Content).X(drag.X+d.tabOrigin()).Y(drag.Y))
			}
		}
	}
	if len(m.paneDocks) == 0 {
		add(m.tabBar, m.composerDock())
	} else {
		for id, d := range m.paneDocks {
			add(m.existingPaneTabBar(id), d)
		}
	}
	return layers
}
