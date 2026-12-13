package tui

import (
	"context"
	"log/slog"
	"math"
	"slices"

	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/tui/page/chat"
	"github.com/docker/docker-agent/pkg/tui/service/tuistate"
)

func (m *appModel) persistPaneWorkspaceState() {
	if m.tuiStore == nil {
		return
	}
	ctx := m.ctx()
	tabs, activeID, err := m.tuiStore.GetTabs(ctx)
	if err != nil {
		slog.WarnContext(ctx, "Failed to read tabs while persisting pane workspaces", "error", err)
		return
	}
	persisted := make(map[string]bool, len(tabs))
	for _, tab := range tabs {
		persisted[tab.SessionID] = true
	}
	liveTabs, _ := m.supervisor.GetTabs()
	toPersisted := make(map[string]string, len(persisted))
	for _, tab := range liveTabs {
		id := m.persistedSessionID(tab.SessionID)
		if persisted[id] {
			toPersisted[tab.SessionID] = id
		}
	}
	state := tuistate.PaneWorkspaceState{Version: tuistate.PaneWorkspaceStateVersion}
	if m.paneWorkspaces.active != nil {
		state.ActiveAnchorSessionID = toPersisted[m.paneWorkspaces.active.anchor]
	}
	for _, owner := range m.paneWorkspaces.order {
		layout := persistPaneLayout(owner.layout.root, toPersisted)
		restore := persistPaneLayout(owner.restore.root, toPersisted)
		groups := persistPaneGroups(owner, layout, restore, toPersisted)
		anchor, focus := toPersisted[owner.anchor], toPersisted[owner.focus]
		if anchor == "" {
			anchor = firstPaneWorkspaceSession(groups, layout, restore)
		}
		if anchor == "" {
			continue
		}
		if focus == "" || !paneWorkspaceContains(groups, layout, restore, focus) {
			focus = anchor
		}
		workspace := tuistate.PaneWorkspace{
			AnchorSessionID: anchor,
			FocusSessionID:  focus,
			Layout:          layout,
			RestoreLayout:   restore,
			Groups:          groups,
		}
		state.Workspaces = append(state.Workspaces, workspace)
	}
	// A partially attached workspace is only a projection of its saved layout.
	// Keep its full topology until every remaining member can be materialized.
	saved, err := m.tuiStore.GetPaneWorkspaceState(ctx)
	if err != nil {
		slog.WarnContext(ctx, "Failed to read saved pane workspaces", "error", err)
		return
	}
	if saved.Version > tuistate.PaneWorkspaceStateVersion {
		return
	}
	retainedV1 := false
	for index, workspace := range saved.Workspaces {
		workspace.Layout = filterPersistedPaneLayout(workspace.Layout, persisted)
		workspace.RestoreLayout = filterPersistedPaneLayout(workspace.RestoreLayout, persisted)
		workspace.Groups = filterPersistedPaneGroups(workspace.Groups, persisted)
		if !persisted[workspace.AnchorSessionID] {
			workspace.AnchorSessionID = firstPaneWorkspaceSession(workspace.Groups, workspace.Layout, workspace.RestoreLayout)
		}
		if workspace.AnchorSessionID == "" {
			continue
		}
		if !persisted[workspace.FocusSessionID] || !paneWorkspaceContains(workspace.Groups, workspace.Layout, workspace.RestoreLayout, workspace.FocusSessionID) {
			workspace.FocusSessionID = workspace.AnchorSessionID
		}
		missing := make(map[string]bool)
		for id := range persisted {
			if !paneWorkspaceContains(workspace.Groups, workspace.Layout, workspace.RestoreLayout, id) {
				continue
			}
			route := m.findTabByPersistedID(id)
			if route == "" || m.pendingRestores[route] != "" {
				missing[id] = true
			}
		}
		if len(missing) == 0 {
			continue
		}
		if saved.Version <= 1 || len(state.Workspaces) == 0 {
			if saved.Version <= 1 {
				retainedV1 = true
			}
			state.Workspaces = slices.DeleteFunc(state.Workspaces, func(live tuistate.PaneWorkspace) bool {
				for id := range persisted {
					if paneWorkspaceContains(workspace.Groups, workspace.Layout, workspace.RestoreLayout, id) &&
						paneWorkspaceContains(live.Groups, live.Layout, live.RestoreLayout, id) {
						return true
					}
				}
				return false
			})
			state.Workspaces = slices.Insert(state.Workspaces, min(index, len(state.Workspaces)), workspace)
			if paneWorkspaceContains(workspace.Groups, workspace.Layout, workspace.RestoreLayout, activeID) {
				state.ActiveAnchorSessionID = workspace.AnchorSessionID
			}
			continue
		}
		mergeMissingSavedMembers(&state.Workspaces[0], workspace, missing)
	}
	if retainedV1 {
		state.Version = saved.Version
	}
	if err := m.tuiStore.SetPaneWorkspaceState(ctx, state); err != nil {
		slog.WarnContext(ctx, "Failed to persist pane workspaces", "error", err)
	}
}

func persistPaneGroups(owner *paneWorkspace, layout, restore *tuistate.PaneLayoutNode, sessionIDs map[string]string) []tuistate.PaneTabGroup {
	seen := make(map[string]bool)
	var groups []tuistate.PaneTabGroup
	for _, group := range owner.groups {
		var tabs []string
		for _, route := range group.tabs {
			id := sessionIDs[route]
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			tabs = append(tabs, id)
		}
		if len(tabs) == 0 {
			continue
		}
		selected := sessionIDs[group.selected]
		if selected == "" || !slices.Contains(tabs, selected) {
			selected = tabs[0]
		}
		groups = append(groups, tuistate.PaneTabGroup{
			Tabs:              tabs,
			SelectedSessionID: selected,
		})
	}
	for _, id := range collectPaneLayoutSessions(layout, restore) {
		if seen[id] {
			continue
		}
		seen[id] = true
		groups = append(groups, tuistate.PaneTabGroup{
			Tabs:              []string{id},
			SelectedSessionID: id,
		})
	}
	return groups
}

func persistPaneLayout(node *splitNode, sessionIDs map[string]string) *tuistate.PaneLayoutNode {
	if node == nil {
		return nil
	}
	if node.first == nil {
		id := sessionIDs[node.session]
		if id == "" {
			return nil
		}
		return &tuistate.PaneLayoutNode{SessionID: id}
	}
	first := persistPaneLayout(node.first, sessionIDs)
	second := persistPaneLayout(node.second, sessionIDs)
	if first == nil {
		return second
	}
	if second == nil {
		return first
	}
	return &tuistate.PaneLayoutNode{Axis: uint8(node.axis), Ratio: node.ratio, First: first, Second: second}
}

func loadPaneLayout(node *tuistate.PaneLayoutNode, routes map[string]string, used map[string]bool) (*splitNode, bool) {
	if node == nil {
		return nil, true
	}
	if node.SessionID != "" {
		if node.First != nil || node.Second != nil {
			return nil, false
		}
		route := routes[node.SessionID]
		if route == "" {
			return nil, true
		}
		if used[route] {
			return nil, false
		}
		used[route] = true
		return &splitNode{session: route}, true
	}
	if node.First == nil || node.Second == nil || node.Axis > uint8(splitRows) || math.IsNaN(node.Ratio) || math.IsInf(node.Ratio, 0) || node.Ratio <= 0 || node.Ratio >= 1 {
		return nil, false
	}
	first, firstOK := loadPaneLayout(node.First, routes, used)
	second, secondOK := loadPaneLayout(node.Second, routes, used)
	if !firstOK || !secondOK {
		return nil, false
	}
	if first == nil {
		return second, true
	}
	if second == nil {
		return first, true
	}
	return &splitNode{axis: splitAxis(node.Axis), ratio: node.Ratio, first: first, second: second}, true
}

func paneLayoutContains(node *tuistate.PaneLayoutNode, id string) bool {
	if node == nil {
		return false
	}
	return node.SessionID == id || paneLayoutContains(node.First, id) || paneLayoutContains(node.Second, id)
}

func paneWorkspaceContains(groups []tuistate.PaneTabGroup, layout, restore *tuistate.PaneLayoutNode, id string) bool {
	if id == "" {
		return false
	}
	for _, group := range groups {
		if slices.Contains(group.Tabs, id) {
			return true
		}
	}
	return paneLayoutContains(layout, id) || paneLayoutContains(restore, id)
}

func firstPaneWorkspaceSession(groups []tuistate.PaneTabGroup, layouts ...*tuistate.PaneLayoutNode) string {
	for _, group := range groups {
		if group.SelectedSessionID != "" && slices.Contains(group.Tabs, group.SelectedSessionID) {
			return group.SelectedSessionID
		}
		if len(group.Tabs) > 0 {
			return group.Tabs[0]
		}
	}
	return firstPaneSession(layouts...)
}

func firstPaneSession(layouts ...*tuistate.PaneLayoutNode) string {
	for _, layout := range layouts {
		if layout == nil {
			continue
		}
		if layout.SessionID != "" {
			return layout.SessionID
		}
		if id := firstPaneSession(layout.First, layout.Second); id != "" {
			return id
		}
	}
	return ""
}

func collectPaneLayoutSessions(layouts ...*tuistate.PaneLayoutNode) []string {
	var ids []string
	seen := make(map[string]bool)
	var walk func(*tuistate.PaneLayoutNode)
	walk = func(node *tuistate.PaneLayoutNode) {
		if node == nil {
			return
		}
		if node.SessionID != "" {
			if !seen[node.SessionID] {
				seen[node.SessionID] = true
				ids = append(ids, node.SessionID)
			}
			return
		}
		walk(node.First)
		walk(node.Second)
	}
	for _, layout := range layouts {
		walk(layout)
	}
	return ids
}

func replaceSplitLeaf(node *splitNode, oldRoute, newRoute string) {
	if node == nil || oldRoute == "" || newRoute == "" || oldRoute == newRoute {
		return
	}
	if node.first == nil {
		if node.session == oldRoute {
			node.session = newRoute
		}
		return
	}
	replaceSplitLeaf(node.first, oldRoute, newRoute)
	replaceSplitLeaf(node.second, oldRoute, newRoute)
}

func (m *appModel) restorePaneWorkspaceState(ctx context.Context, store *tuistate.Store) {
	state, err := store.GetPaneWorkspaceState(ctx)
	if err != nil {
		slog.WarnContext(ctx, "Failed to read saved pane workspaces", "error", err)
		return
	}
	if state.Version > tuistate.PaneWorkspaceStateVersion {
		slog.WarnContext(ctx, "Ignoring pane workspace state from a newer version", "version", state.Version)
		return
	}
	tabs, _ := m.supervisor.GetTabs()
	if len(tabs) == 0 {
		return
	}
	routes := make(map[string]string, len(tabs))
	for _, tab := range tabs {
		persisted := m.persistedSessionID(tab.SessionID)
		routes[persisted] = tab.SessionID
	}
	activeRoute := m.pendingActiveTab
	if activeRoute == "" {
		activeRoute = m.supervisor.ActiveID()
	}
	activePersisted := ""
	if activeRoute != "" {
		activePersisted = m.persistedSessionID(activeRoute)
	}

	primaryIdx := selectPrimarySavedWorkspace(state, routes, activePersisted)
	owner := &paneWorkspace{groupByRoute: make(map[string]*paneGroup)}
	used := make(map[string]bool)

	if primaryIdx >= 0 {
		saved := state.Workspaces[primaryIdx]
		if len(saved.Groups) > 0 {
			restoreV2Workspace(owner, saved, routes, used)
		} else {
			restoreV1Workspace(owner, saved, routes, used)
		}
	}

	if len(owner.groups) == 0 {
		root := activeRoute
		if root == "" {
			root = tabs[0].SessionID
		}
		group := &paneGroup{tabs: []string{root}, selected: root}
		owner.groups = []*paneGroup{group}
		owner.groupByRoute[root] = group
		owner.layout = newSplitLayout(root)
		owner.anchor = root
		owner.focus = root
		used[root] = true
	}

	// Determine focus and ensure the focused tab is selected in its group.
	if activeRoute != "" && owner.groupByRoute[activeRoute] != nil {
		owner.focus = activeRoute
	}
	if owner.focus == "" || owner.groupByRoute[owner.focus] == nil {
		owner.focus = owner.groups[0].selected
	}
	if focusGroup := owner.groupByRoute[owner.focus]; focusGroup != nil && focusGroup.selected != owner.focus {
		oldSelected := focusGroup.selected
		focusGroup.selected = owner.focus
		replaceSplitLeaf(owner.layout.root, oldSelected, owner.focus)
		replaceSplitLeaf(owner.restore.root, oldSelected, owner.focus)
	}
	if owner.anchor == "" || owner.groupByRoute[owner.anchor] == nil {
		owner.anchor = owner.groups[0].selected
	}
	if owner.layout.root == nil {
		owner.layout = newSplitLayout(owner.focus)
	}

	focusGroup := owner.groupByRoute[owner.focus]
	// Migrate any remaining tabs from other v1 windows first to preserve their relative order.
	for i, saved := range state.Workspaces {
		if i == primaryIdx {
			continue
		}
		for _, id := range savedWorkspaceMemberIDs(saved) {
			route := routes[id]
			if route == "" || used[route] {
				continue
			}
			used[route] = true
			focusGroup.tabs = append(focusGroup.tabs, route)
			owner.groupByRoute[route] = focusGroup
		}
	}
	// Append any remaining unrepresented open tabs to the focus group.
	for _, tab := range tabs {
		if used[tab.SessionID] {
			continue
		}
		used[tab.SessionID] = true
		focusGroup.tabs = append(focusGroup.tabs, tab.SessionID)
		owner.groupByRoute[tab.SessionID] = focusGroup
	}

	workspaces := paneWorkspaces{
		active:  owner,
		byRoute: make(map[string]*paneWorkspace, len(used)),
		order:   []*paneWorkspace{owner},
	}
	for route := range owner.groupByRoute {
		workspaces.byRoute[route] = owner
	}
	m.paneWorkspaces = workspaces
	m.panes = splitLayout{root: splitClone(owner.layout.root)}
	if m.panes.root == nil {
		m.panes = newSplitLayout(owner.focus)
	}
	m.viewCacheValid = false
}

func selectPrimarySavedWorkspace(state tuistate.PaneWorkspaceState, routes map[string]string, activePersisted string) int {
	if activePersisted != "" {
		for i, saved := range state.Workspaces {
			if paneWorkspaceContains(saved.Groups, saved.Layout, saved.RestoreLayout, activePersisted) {
				return i
			}
		}
	}
	if state.ActiveAnchorSessionID != "" {
		for i, saved := range state.Workspaces {
			if saved.AnchorSessionID == state.ActiveAnchorSessionID && savedWorkspaceHasLiveRoute(saved, routes) {
				return i
			}
		}
	}
	for i, saved := range state.Workspaces {
		if savedWorkspaceHasLiveRoute(saved, routes) {
			return i
		}
	}
	return -1
}

func savedWorkspaceHasLiveRoute(saved tuistate.PaneWorkspace, routes map[string]string) bool {
	for _, id := range savedWorkspaceMemberIDs(saved) {
		if routes[id] != "" {
			return true
		}
	}
	return false
}

func savedWorkspaceMemberIDs(saved tuistate.PaneWorkspace) []string {
	var ids []string
	seen := make(map[string]bool)
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, group := range saved.Groups {
		for _, id := range group.Tabs {
			add(id)
		}
	}
	for _, id := range collectPaneLayoutSessions(saved.Layout, saved.RestoreLayout) {
		add(id)
	}
	return ids
}

func restoreV2Workspace(owner *paneWorkspace, saved tuistate.PaneWorkspace, routes map[string]string, used map[string]bool) {
	leafRoutes := make(map[string]string, len(routes))
	for k, v := range routes {
		leafRoutes[k] = v
	}

	var restoredGroups []*paneGroup
	for _, savedGroup := range saved.Groups {
		var groupTabs []string
		for _, id := range savedGroup.Tabs {
			route := routes[id]
			if route == "" || used[route] {
				continue
			}
			used[route] = true
			groupTabs = append(groupTabs, route)
		}
		if len(groupTabs) == 0 {
			continue
		}
		selected := routes[savedGroup.SelectedSessionID]
		if selected == "" || !slices.Contains(groupTabs, selected) {
			selected = groupTabs[0]
			// Preserve split slot if the previously selected tab is unavailable.
			if savedGroup.SelectedSessionID != "" {
				leafRoutes[savedGroup.SelectedSessionID] = selected
			}
		}
		restoredGroups = append(restoredGroups, &paneGroup{tabs: groupTabs, selected: selected})
	}

	layoutRoutes, restoreRoutes := make(map[string]bool), make(map[string]bool)
	layout, layoutOK := loadPaneLayout(saved.Layout, leafRoutes, layoutRoutes)
	restore, restoreOK := loadPaneLayout(saved.RestoreLayout, leafRoutes, restoreRoutes)
	if !layoutOK {
		layout = nil
	}
	if !restoreOK {
		restore = nil
	}

	layoutMembers := splitLayout{root: layout}.Sessions()
	restoreMembers := splitLayout{root: restore}.Sessions()
	inTree := make(map[string]bool, len(layoutMembers)+len(restoreMembers))
	for _, id := range layoutMembers {
		inTree[id] = true
	}
	for _, id := range restoreMembers {
		inTree[id] = true
	}

	var orphanTabs []string
	for _, group := range restoredGroups {
		if inTree[group.selected] {
			owner.groups = append(owner.groups, group)
			for _, route := range group.tabs {
				owner.groupByRoute[route] = group
			}
			continue
		}
		// If another tab in this group is already in the tree, select it.
		promoted := ""
		for _, route := range group.tabs {
			if inTree[route] {
				promoted = route
				break
			}
		}
		if promoted != "" {
			group.selected = promoted
			owner.groups = append(owner.groups, group)
			for _, route := range group.tabs {
				owner.groupByRoute[route] = group
			}
			continue
		}
		orphanTabs = append(orphanTabs, group.tabs...)
	}

	// Ensure every tree leaf has a group.
	for _, leaf := range append(slices.Clone(layoutMembers), restoreMembers...) {
		if owner.groupByRoute[leaf] != nil {
			continue
		}
		group := &paneGroup{tabs: []string{leaf}, selected: leaf}
		owner.groups = append(owner.groups, group)
		owner.groupByRoute[leaf] = group
		used[leaf] = true
	}

	if len(owner.groups) == 0 && len(orphanTabs) > 0 {
		group := &paneGroup{tabs: orphanTabs, selected: orphanTabs[0]}
		owner.groups = []*paneGroup{group}
		for _, route := range orphanTabs {
			owner.groupByRoute[route] = group
		}
		layout = newSplitLayout(group.selected).root
		orphanTabs = nil
	}

	owner.layout = splitLayout{root: layout}
	owner.restore = splitLayout{root: restore}
	owner.anchor = routes[saved.AnchorSessionID]
	owner.focus = routes[saved.FocusSessionID]

	if len(orphanTabs) > 0 && len(owner.groups) > 0 {
		target := owner.groupByRoute[owner.focus]
		if target == nil {
			target = owner.groups[0]
		}
		for _, route := range orphanTabs {
			target.tabs = append(target.tabs, route)
			owner.groupByRoute[route] = target
		}
	}
}

func restoreV1Workspace(owner *paneWorkspace, saved tuistate.PaneWorkspace, routes map[string]string, used map[string]bool) {
	layoutRoutes, restoreRoutes := make(map[string]bool), make(map[string]bool)
	layout, ok := loadPaneLayout(saved.Layout, routes, layoutRoutes)
	if !ok {
		return
	}
	restore, ok := loadPaneLayout(saved.RestoreLayout, routes, restoreRoutes)
	if !ok {
		return
	}
	layoutMembers := splitLayout{root: layout}.Sessions()
	restoreMembers := splitLayout{root: restore}.Sessions()
	focus := routes[saved.FocusSessionID]
	if slices.ContainsFunc(restoreMembers, func(id string) bool { return slices.Contains(layoutMembers, id) && id != focus }) {
		return
	}
	members := slices.Clone(layoutMembers)
	for _, id := range restoreMembers {
		if !slices.Contains(members, id) {
			members = append(members, id)
		}
	}
	if len(members) == 0 {
		return
	}
	for _, id := range members {
		used[id] = true
		group := &paneGroup{tabs: []string{id}, selected: id}
		owner.groups = append(owner.groups, group)
		owner.groupByRoute[id] = group
	}
	owner.layout = splitLayout{root: layout}
	owner.restore = splitLayout{root: restore}
	owner.anchor = routes[saved.AnchorSessionID]
	owner.focus = focus
}

func (m *appModel) ensurePaneWorkspaceComponents() tea.Cmd {
	owner := m.paneWorkspaces.active
	if owner == nil {
		return nil
	}
	var commands []tea.Cmd
	for _, id := range owner.layout.Sessions() {
		if m.chatPages[id] != nil || m.pendingRestores[id] != "" {
			continue
		}
		runner := m.supervisor.GetRunner(id)
		if runner == nil || runner.App == nil || runner.App.Session() == nil {
			continue
		}
		if runner.App.Session().ID != m.persistedSessionID(id) {
			continue
		}
		m.createSessionComponents(id, runner.App, runner.App.Session())
		m.restoreTabSidebar(id)
		page, editor := m.chatPages[id], m.editors[id]
		commands = append(commands, m.initRestoredPage(id, runner.App), chat.WatchGitBranch(page), editor.Init())
	}
	return tea.Batch(commands...)
}

func filterPersistedPaneGroups(groups []tuistate.PaneTabGroup, persisted map[string]bool) []tuistate.PaneTabGroup {
	if len(groups) == 0 {
		return nil
	}
	var filtered []tuistate.PaneTabGroup
	for _, group := range groups {
		var tabs []string
		for _, id := range group.Tabs {
			if persisted[id] {
				tabs = append(tabs, id)
			}
		}
		if len(tabs) == 0 {
			continue
		}
		selected := group.SelectedSessionID
		if !slices.Contains(tabs, selected) {
			selected = tabs[0]
		}
		filtered = append(filtered, tuistate.PaneTabGroup{
			Tabs:              tabs,
			SelectedSessionID: selected,
		})
	}
	return filtered
}

func filterPersistedPaneLayout(node *tuistate.PaneLayoutNode, persisted map[string]bool) *tuistate.PaneLayoutNode {
	if node == nil {
		return nil
	}
	if node.SessionID != "" {
		if !persisted[node.SessionID] {
			return nil
		}
		copy := *node
		return &copy
	}
	first := filterPersistedPaneLayout(node.First, persisted)
	second := filterPersistedPaneLayout(node.Second, persisted)
	if first == nil {
		return second
	}
	if second == nil {
		return first
	}
	copy := *node
	copy.First, copy.Second = first, second
	return &copy
}

func mergeMissingSavedMembers(live *tuistate.PaneWorkspace, saved tuistate.PaneWorkspace, missing map[string]bool) {
	merged := make(map[string]bool)
	for _, group := range live.Groups {
		for _, id := range group.Tabs {
			merged[id] = true
		}
	}
	for _, savedGroup := range saved.Groups {
		var groupMissing []string
		for _, id := range savedGroup.Tabs {
			if missing[id] && !merged[id] {
				groupMissing = append(groupMissing, id)
			}
		}
		if len(groupMissing) == 0 {
			continue
		}
		targetIdx := -1
		for i, liveGroup := range live.Groups {
			if slices.ContainsFunc(savedGroup.Tabs, func(id string) bool { return slices.Contains(liveGroup.Tabs, id) }) {
				targetIdx = i
				break
			}
		}
		if targetIdx >= 0 {
			for _, id := range groupMissing {
				live.Groups[targetIdx].Tabs = append(live.Groups[targetIdx].Tabs, id)
				merged[id] = true
			}
		} else {
			selected := savedGroup.SelectedSessionID
			if !slices.Contains(groupMissing, selected) {
				selected = groupMissing[0]
			}
			live.Groups = append(live.Groups, tuistate.PaneTabGroup{
				Tabs:              groupMissing,
				SelectedSessionID: selected,
			})
			for _, id := range groupMissing {
				merged[id] = true
			}
		}
	}
}
