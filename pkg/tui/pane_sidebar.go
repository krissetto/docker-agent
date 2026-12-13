package tui

import "log/slog"

func (m *appModel) persistPaneSidebar(id string) {
	page := m.chatPages[id]
	if m.tuiStore == nil || page == nil || m.hideSidebar {
		return
	}
	s := page.GetSidebarSettings()
	if err := m.tuiStore.SetTabSidebar(m.ctx(), m.persistedSessionID(id), s.Collapsed, s.PreferredWidth); err != nil {
		slog.WarnContext(m.ctx(), "Failed to persist tab sidebar settings", "error", err)
	}
}

func (m *appModel) restoreTabSidebar(id string) {
	if settings, ok := m.pendingSidebars[id]; ok && m.chatPages[id] != nil {
		m.chatPages[id].SetSidebarSettings(settings)
		delete(m.pendingSidebars, id)
	}
}
