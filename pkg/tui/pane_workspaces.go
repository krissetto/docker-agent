package tui

import (
	"log/slog"
	"slices"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/tui/messages"
)

type paneGroup struct {
	tabs     []string
	selected string
}

// Workspaces retain presentation only. Canonical pages, drafts and runners stay
// in their existing route-keyed owners. Disk restoration remains session-based.
type paneWorkspace struct {
	layout        splitLayout
	anchor, focus string
	restore       splitLayout
	groups        []*paneGroup
	groupByRoute  map[string]*paneGroup
}

type paneWorkspaces struct {
	active  *paneWorkspace
	byRoute map[string]*paneWorkspace
	order   []*paneWorkspace
}

func (o *paneWorkspace) ensureGroups() {
	if o == nil {
		return
	}
	if o.groupByRoute == nil {
		o.groupByRoute = make(map[string]*paneGroup)
	}
	if len(o.groups) == 0 && o.layout.root != nil {
		for _, id := range o.layout.Sessions() {
			g := &paneGroup{tabs: []string{id}, selected: id}
			o.groups = append(o.groups, g)
			o.groupByRoute[id] = g
		}
	}
}

func (o *paneWorkspace) focusedGroup() *paneGroup {
	if o == nil {
		return nil
	}
	o.ensureGroups()
	if g := o.groupByRoute[o.focus]; g != nil {
		return g
	}
	if len(o.groups) > 0 {
		return o.groups[0]
	}
	return nil
}

func (o *paneWorkspace) addTabToGroup(g *paneGroup, id string) {
	if o.groupByRoute == nil {
		o.groupByRoute = make(map[string]*paneGroup)
	}
	if !slices.Contains(g.tabs, id) {
		g.tabs = append(g.tabs, id)
	}
	o.groupByRoute[id] = g
}

func (o *paneWorkspace) removeGroup(g *paneGroup) {
	for _, id := range g.tabs {
		if o.groupByRoute[id] == g {
			delete(o.groupByRoute, id)
		}
	}
	o.groups = slices.DeleteFunc(o.groups, func(cur *paneGroup) bool { return cur == g })
}

func groupReplacementTab(g *paneGroup, excluding string) string {
	idx := slices.Index(g.tabs, excluding)
	if idx < 0 {
		for _, id := range g.tabs {
			if id != excluding {
				return id
			}
		}
		return ""
	}
	if idx+1 < len(g.tabs) {
		return g.tabs[idx+1]
	}
	if idx-1 >= 0 {
		return g.tabs[idx-1]
	}
	return ""
}

func (o *paneWorkspace) syncGroupsWithLayout(layout splitLayout) {
	o.ensureGroups()
	leaves := layout.Sessions()
	leafSet := make(map[string]bool, len(leaves))
	for _, id := range leaves {
		leafSet[id] = true
	}

	// First pass: ensure every leaf is the selected tab of its own group.
	for _, id := range leaves {
		g := o.groupByRoute[id]
		if g == nil {
			g = &paneGroup{tabs: []string{id}, selected: id}
			o.groups = append(o.groups, g)
			o.groupByRoute[id] = g
			continue
		}
		if g.selected == id {
			continue
		}
		if leafSet[g.selected] {
			// Both g.selected and id are visible leaves: id was split out into its own group.
			g.tabs = slices.DeleteFunc(g.tabs, func(t string) bool { return t == id })
			ng := &paneGroup{tabs: []string{id}, selected: id}
			o.groups = append(o.groups, ng)
			o.groupByRoute[id] = ng
		} else {
			// id replaced g.selected in this group.
			g.selected = id
		}
	}

	// Second pass: if any group has no visible leaf, merge its tabs into the first visible group
	// so no tabs are ever lost.
	var surviving *paneGroup
	if len(leaves) > 0 {
		surviving = o.groupByRoute[leaves[0]]
	}
	var kept []*paneGroup
	for _, g := range o.groups {
		if len(g.tabs) == 0 {
			continue
		}
		if leafSet[g.selected] {
			kept = append(kept, g)
			continue
		}
		if surviving != nil && surviving != g {
			for _, t := range g.tabs {
				o.addTabToGroup(surviving, t)
			}
		} else {
			kept = append(kept, g)
		}
	}
	o.groups = kept
}

func (m *appModel) savePaneWorkspace(fallback string) {
	w := &m.paneWorkspaces
	if w.byRoute == nil {
		w.byRoute = make(map[string]*paneWorkspace)
		if m.panes.root == nil && fallback != "" {
			m.panes = newSplitLayout(fallback)
		}
		if m.panes.root != nil {
			w.active = &paneWorkspace{
				layout:       m.panes,
				anchor:       fallback,
				focus:        fallback,
				groupByRoute: make(map[string]*paneGroup),
			}
			w.active.ensureGroups()
			w.order = append(w.order, w.active)
			for _, id := range m.panes.Sessions() {
				w.byRoute[id] = w.active
			}
		}
	}
	if w.active != nil {
		w.active.ensureGroups()
		w.active.layout = m.panes
		if w.byRoute[m.paneFocus()] == w.active &&
			(m.pendingActiveTab == "" || w.byRoute[m.pendingActiveTab] != w.active) {
			w.active.focus = m.paneFocus()
		}
	}
}

func (w *paneWorkspaces) detach(id string) {
	owner := w.byRoute[id]
	if owner == nil {
		return
	}
	owner.ensureGroups()
	delete(w.byRoute, id)
	if g := owner.groupByRoute[id]; g != nil {
		replacement := groupReplacementTab(g, id)
		g.tabs = slices.DeleteFunc(g.tabs, func(t string) bool { return t == id })
		delete(owner.groupByRoute, id)
		if len(g.tabs) == 0 {
			owner.removeGroup(g)
			owner.layout = splitLayout{root: splitRemove(splitClone(owner.layout.root), id)}
			owner.restore = splitLayout{root: splitRemove(splitClone(owner.restore.root), id)}
		} else if g.selected == id {
			g.selected = replacement
			if owner.layout.Contains(id) {
				owner.layout, _ = owner.layout.Replace(id, replacement)
			}
			if owner.restore.Contains(id) {
				owner.restore, _ = owner.restore.Replace(id, replacement)
			}
		}
		if owner.focus == id {
			if len(g.tabs) > 0 {
				owner.focus = g.selected
			} else if leaves := owner.layout.Sessions(); len(leaves) > 0 {
				owner.focus = leaves[0]
			} else {
				owner.focus = ""
			}
		}
		if owner.anchor == id {
			if len(g.tabs) > 0 {
				owner.anchor = g.selected
			} else {
				owner.anchor = ""
			}
		}
	} else {
		owner.layout = splitLayout{root: splitRemove(splitClone(owner.layout.root), id)}
		owner.restore = splitLayout{root: splitRemove(splitClone(owner.restore.root), id)}
		if owner.focus == id {
			owner.focus = ""
		}
		if owner.anchor == id {
			owner.anchor = ""
		}
	}
	w.prune()
}

// Explicit edits move their leaves into the active workspace.
func (m *appModel) commitPaneWorkspace(layout splitLayout) {
	m.commitPaneSplit(layout, "")
}

// commitPaneSplit commits a split layout where movedSource (if non-empty) is
// explicitly transferred out of its previous group into a new group, leaving
// any hidden siblings in the original group.
func (m *appModel) commitPaneSplit(layout splitLayout, movedSource string) {
	m.savePaneWorkspace(m.paneFocus())
	w := &m.paneWorkspaces
	if w.active == nil {
		w.active = &paneWorkspace{
			anchor:       m.paneFocus(),
			focus:        m.paneFocus(),
			groupByRoute: make(map[string]*paneGroup),
		}
		w.order = append(w.order, w.active)
	}
	for _, id := range layout.Sessions() {
		if w.byRoute[id] != nil && w.byRoute[id] != w.active {
			w.detach(id)
		}
	}
	w.active.ensureGroups()
	if movedSource != "" && layout.Contains(movedSource) {
		if g := w.active.groupByRoute[movedSource]; g != nil && len(g.tabs) > 1 {
			replacement := groupReplacementTab(g, movedSource)
			g.tabs = slices.DeleteFunc(g.tabs, func(t string) bool { return t == movedSource })
			if g.selected == movedSource {
				// Prefer whichever remaining tab in g is now a visible leaf in layout.
				g.selected = replacement
				for _, t := range g.tabs {
					if layout.Contains(t) {
						g.selected = t
						break
					}
				}
			}
			ng := &paneGroup{tabs: []string{movedSource}, selected: movedSource}
			w.active.groups = append(w.active.groups, ng)
			w.active.groupByRoute[movedSource] = ng
		}
	}
	m.panes = layout
	w.active.layout = layout
	w.active.restore = splitLayout{}
	w.active.syncGroupsWithLayout(layout)
	for _, id := range w.members(w.active) {
		w.byRoute[id] = w.active
	}
	w.prune()
	m.refreshWorkspaceTabs()
	m.viewCacheValid = false
	m.persistPaneWorkspaceState()
}

// isPaneFocusChange reports whether switching from old to next moves focus
// between two different pane groups in the active split workspace.
func (m *appModel) isPaneFocusChange(old, next string) bool {
	if old == "" || next == "" || old == next {
		return false
	}
	w := m.paneWorkspaces.active
	if w == nil {
		return false
	}
	w.ensureGroups()
	if m.paneWorkspaces.byRoute[old] != w || m.paneWorkspaces.byRoute[next] != w {
		return false
	}
	oldGroup := w.groupByRoute[old]
	nextGroup := w.groupByRoute[next]
	return oldGroup != nil && nextGroup != nil && oldGroup != nextGroup
}

func (m *appModel) switchPaneWorkspace(old, next string) {
	m.savePaneWorkspace(old)
	w := &m.paneWorkspaces
	if w.active == nil {
		if next == "" {
			return
		}
		owner := &paneWorkspace{
			layout:       newSplitLayout(next),
			anchor:       next,
			focus:        next,
			groupByRoute: make(map[string]*paneGroup),
		}
		owner.ensureGroups()
		w.active = owner
		w.order = append(w.order, owner)
		w.byRoute[next] = owner
		m.panes = owner.layout
		m.viewCacheValid = false
		return
	}
	w.active.ensureGroups()
	if w.byRoute[next] == w.active {
		g := w.active.groupByRoute[next]
		if g != nil {
			if g.selected != next {
				if w.active.layout.Contains(g.selected) {
					w.active.layout, _ = w.active.layout.Replace(g.selected, next)
					m.panes = w.active.layout
				}
				g.selected = next
				m.viewCacheValid = false
			}
			if !w.active.layout.Contains(next) {
				if w.active.restore.Contains(next) {
					m.panes = splitLayout{root: splitClone(w.active.restore.root)}
					w.active.layout, w.active.restore = m.panes, splitLayout{}
				} else if w.active.layout.root == nil {
					w.active.layout = newSplitLayout(next)
					m.panes = w.active.layout
				}
				m.viewCacheValid = false
			}
		}
		w.active.focus = next
		return
	}
	// New session joins the focused group of the active workspace.
	if w.byRoute[next] == nil {
		g := w.active.focusedGroup()
		if g == nil {
			g = &paneGroup{tabs: []string{next}, selected: next}
			w.active.groups = append(w.active.groups, g)
			w.active.groupByRoute[next] = g
			w.active.layout = newSplitLayout(next)
		} else {
			prevSelected := g.selected
			w.active.addTabToGroup(g, next)
			if prevSelected != "" && w.active.layout.Contains(prevSelected) {
				w.active.layout, _ = w.active.layout.Replace(prevSelected, next)
			} else if w.active.layout.root == nil {
				w.active.layout = newSplitLayout(next)
			}
			g.selected = next
		}
		w.byRoute[next] = w.active
		w.active.focus = next
		m.panes = w.active.layout
		m.viewCacheValid = false
		return
	}
	// Legacy multi-workspace compatibility path.
	m.cancelPaneGesture()
	owner := w.byRoute[next]
	w.active = owner
	owner.focus = next
	if !owner.layout.Contains(next) && owner.restore.Contains(next) {
		owner.layout, owner.restore = owner.restore, splitLayout{}
	}
	m.panes = splitLayout{root: splitClone(owner.layout.root)}
	owner.layout = m.panes
	m.viewCacheValid = false
}

func (m *appModel) closePaneWorkspaceRoute(id string) {
	m.savePaneWorkspace(m.paneFocus())
	w := &m.paneWorkspaces
	w.detach(id)
	if w.active != nil {
		if w.active.layout.root == nil {
			w.active.layout, w.active.restore = w.active.restore, splitLayout{}
		}
		m.panes = w.active.layout
		if m.panes.root == nil {
			w.active = nil
		}
	}
	m.viewCacheValid = false
	m.persistPaneWorkspaceState()
}

// Hosted acquisition can replace a placeholder route with an existing route.
// Preserve the placeholder's workspace and group, moving the canonical route only once.
func (m *appModel) replacePaneWorkspaceRoute(old, next string) {
	if old == "" || next == "" || old == next {
		return
	}
	m.savePaneWorkspace(m.paneFocus())
	w := &m.paneWorkspaces
	owner := w.byRoute[old]
	if owner == nil {
		return
	}
	m.cancelPaneGesture()
	w.detach(next)
	owner.ensureGroups()
	if g := owner.groupByRoute[old]; g != nil {
		if idx := slices.Index(g.tabs, old); idx >= 0 {
			g.tabs[idx] = next
		}
		if g.selected == old {
			g.selected = next
		}
		delete(owner.groupByRoute, old)
		owner.groupByRoute[next] = g
	}
	owner.layout, _ = owner.layout.Replace(old, next)
	delete(w.byRoute, old)
	w.byRoute[next] = owner
	if owner.anchor == old {
		owner.anchor = next
	}
	if owner.focus == old {
		owner.focus = next
	}
	owner.restore, _ = owner.restore.Replace(old, next)
	if w.active != nil {
		if w.active.layout.root == nil {
			w.active.layout, w.active.restore = w.active.restore, splitLayout{}
		}
		m.panes = w.active.layout
		if m.panes.root == nil {
			w.active = nil
		}
	}
	m.viewCacheValid = false
}

func (w *paneWorkspaces) members(owner *paneWorkspace) []string {
	if owner == nil {
		return nil
	}
	var ids []string
	if len(owner.groups) > 0 {
		for _, g := range owner.groups {
			for _, id := range g.tabs {
				if w.byRoute[id] == owner && !slices.Contains(ids, id) {
					ids = append(ids, id)
				}
			}
		}
		return ids
	}
	for _, id := range owner.layout.Sessions() {
		if w.byRoute[id] == owner {
			ids = append(ids, id)
		}
	}
	for _, id := range owner.restore.Sessions() {
		if w.byRoute[id] == owner && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

func (w *paneWorkspaces) prune() {
	w.order = slices.DeleteFunc(w.order, func(owner *paneWorkspace) bool {
		ids := w.members(owner)
		if len(ids) == 0 {
			return true
		}
		if !slices.Contains(ids, owner.anchor) {
			owner.anchor = ids[0]
		}
		if !slices.Contains(ids, owner.focus) {
			owner.focus = ids[0]
		}
		return false
	})
}

func (m *appModel) refreshWorkspaceTabs() tea.Cmd {
	if m.tabBar == nil && m.rootTabBar == nil && len(m.paneGroupTabBars) == 0 {
		return nil
	}
	w := &m.paneWorkspaces
	infos := make(map[string]messages.TabInfo, len(m.tabInfos))
	keep := make(map[string]bool, len(m.tabInfos)+len(w.byRoute))
	for _, tab := range m.tabInfos {
		infos[tab.SessionID] = tab
		keep[tab.SessionID] = true
	}
	for id := range w.byRoute {
		keep[id] = true
	}
	m.prunePaneTabBars(keep)
	return m.setWorkspaceTabsOnBars(infos)
}

func (m *appModel) syncPaneWorkspaceTabs() bool {
	m.savePaneWorkspace(m.paneFocus())
	w := &m.paneWorkspaces
	changed := false
	for id := range w.byRoute {
		if !slices.ContainsFunc(m.tabInfos, func(tab messages.TabInfo) bool { return tab.SessionID == id }) {
			w.detach(id)
			changed = true
		}
	}
	for _, tab := range m.tabInfos {
		if w.byRoute[tab.SessionID] != nil {
			continue
		}
		if w.active == nil {
			owner := &paneWorkspace{
				layout:       newSplitLayout(tab.SessionID),
				anchor:       tab.SessionID,
				focus:        tab.SessionID,
				groupByRoute: make(map[string]*paneGroup),
			}
			owner.ensureGroups()
			w.active = owner
			w.order = append(w.order, owner)
			w.byRoute[tab.SessionID] = owner
			if m.panes.root == nil {
				m.panes = owner.layout
			}
		} else {
			g := w.active.focusedGroup()
			if g == nil {
				g = &paneGroup{tabs: []string{tab.SessionID}, selected: tab.SessionID}
				w.active.groups = append(w.active.groups, g)
				w.active.groupByRoute[tab.SessionID] = g
			} else {
				w.active.addTabToGroup(g, tab.SessionID)
			}
			w.byRoute[tab.SessionID] = w.active
		}
		changed = true
	}
	return changed
}

func (m *appModel) workspaceTabFocus(id string) string {
	if owner := m.paneWorkspaces.byRoute[id]; owner != nil && owner.anchor == id {
		return owner.focus
	}
	return id
}

func (m *appModel) paneGroupTabs(id string) []string {
	w := &m.paneWorkspaces
	if w.active != nil {
		w.active.ensureGroups()
		if g := w.active.groupByRoute[id]; g != nil {
			return slices.Clone(g.tabs)
		}
		if id == "" {
			if g := w.active.focusedGroup(); g != nil {
				return slices.Clone(g.tabs)
			}
		}
	}
	if owner := w.byRoute[id]; owner != nil {
		owner.ensureGroups()
		if g := owner.groupByRoute[id]; g != nil {
			return slices.Clone(g.tabs)
		}
	}
	// Fallback before startup hydration or when tabInfos are mocked in single-pane view.
	if len(m.tabInfos) > 0 && (m.panes.root == nil || len(m.panes.Sessions()) <= 1) {
		ids := make([]string, 0, len(m.tabInfos))
		for _, tab := range m.tabInfos {
			ids = append(ids, tab.SessionID)
		}
		if id == "" || slices.Contains(ids, id) {
			return ids
		}
	}
	if id != "" {
		return []string{id}
	}
	return nil
}

func (m *appModel) movePaneTab(source, target string, index int) tea.Cmd {
	if source == "" || target == "" {
		return nil
	}
	m.savePaneWorkspace(m.paneFocus())
	owner := m.paneWorkspaces.active
	if owner == nil {
		return nil
	}
	owner.ensureGroups()
	srcGroup := owner.groupByRoute[source]
	dstGroup := owner.groupByRoute[target]
	if srcGroup == nil || dstGroup == nil {
		return nil
	}
	if srcGroup == dstGroup {
		fromIdx := slices.Index(srcGroup.tabs, source)
		if fromIdx < 0 {
			return nil
		}
		index = max(0, min(index, len(srcGroup.tabs)-1))
		if fromIdx == index {
			return nil
		}
		srcGroup.tabs = slices.Delete(srcGroup.tabs, fromIdx, fromIdx+1)
		srcGroup.tabs = slices.Insert(srcGroup.tabs, index, source)
		m.syncSupervisorTabOrder()
		m.persistPaneWorkspaceState()
		tabCmd := m.refreshWorkspaceTabs()
		m.viewCacheValid = false
		return tabCmd
	}

	// If the dragged tab or the source group's replacement tab is pending lazy
	// restore or not yet hydrated, hydrate asynchronously before mutating group
	// membership or supervisor order.
	if m.chatPages[source] == nil || m.pendingRestores[source] != "" {
		return m.beginPaneMoveHydration(source, source, target, index)
	}
	if srcGroup.selected == source && len(srcGroup.tabs) > 1 {
		if replacement := groupReplacementTab(srcGroup, source); replacement != "" &&
			(m.chatPages[replacement] == nil || m.pendingRestores[replacement] != "") {
			return m.beginPaneMoveHydration(replacement, source, target, index)
		}
	}

	// Moving a single tab from srcGroup to dstGroup.
	replacement := groupReplacementTab(srcGroup, source)
	srcGroup.tabs = slices.DeleteFunc(srcGroup.tabs, func(t string) bool { return t == source })
	delete(owner.groupByRoute, source)

	if len(srcGroup.tabs) == 0 {
		owner.removeGroup(srcGroup)
		owner.layout = splitLayout{root: splitRemove(splitClone(owner.layout.root), source)}
	} else if srcGroup.selected == source {
		srcGroup.selected = replacement
		if owner.layout.Contains(source) {
			owner.layout, _ = owner.layout.Replace(source, replacement)
		}
	}

	index = max(0, min(index, len(dstGroup.tabs)))
	dstGroup.tabs = slices.Insert(dstGroup.tabs, index, source)
	owner.groupByRoute[source] = dstGroup

	prevDstSelected := dstGroup.selected
	dstGroup.selected = source
	if prevDstSelected != "" && owner.layout.Contains(prevDstSelected) {
		owner.layout, _ = owner.layout.Replace(prevDstSelected, source)
	} else if owner.layout.root == nil {
		owner.layout = newSplitLayout(source)
	}

	m.panes = owner.layout
	owner.focus = source
	m.viewCacheValid = false
	m.syncSupervisorTabOrder()
	_, switchCmd := m.handleSwitchTab(source)
	return tea.Batch(switchCmd, m.refreshWorkspaceTabs())
}

func (m *appModel) syncSupervisorTabOrder() {
	w := &m.paneWorkspaces
	if m.supervisor == nil {
		return
	}
	var routes []string
	for _, workspace := range w.order {
		routes = append(routes, w.members(workspace)...)
	}
	for to, route := range routes {
		tabs, _ := m.supervisor.GetTabs()
		for from, tab := range tabs {
			if tab.SessionID == route {
				m.supervisor.ReorderTab(from, to)
				break
			}
		}
	}
	if m.tuiStore != nil {
		var ids []string
		for _, workspace := range w.order {
			for _, route := range w.members(workspace) {
				ids = append(ids, m.persistedSessionID(route))
			}
		}
		if err := m.persistTabOrder(ids); err != nil {
			slog.Warn("Failed to persist tab reorder", "error", err)
		}
		m.persistPaneWorkspaceState()
	}
}

func (m *appModel) hidePaneWorkspace(layout splitLayout) {
	m.savePaneWorkspace(m.paneFocus())
	owner := m.paneWorkspaces.active
	if owner == nil {
		return
	}
	owner.layout, m.panes = layout, layout
	owner.restore = splitLayout{}
	owner.syncGroupsWithLayout(layout)
	m.refreshWorkspaceTabs()
	m.viewCacheValid = false
	m.persistPaneWorkspaceState()
}
