package runtime

import "github.com/docker/docker-agent/pkg/harness"

// HarnessPlanEvent is the read-only execution plan an external harness
// reports. Each event replaces the previous plan for the agent.
type HarnessPlanEvent struct {
	AgentContext

	Type      string             `json:"type"`
	SessionID string             `json:"session_id"`
	Entries   []HarnessPlanEntry `json:"entries"`
}

// HarnessPlanEntry is one step of a harness plan.
type HarnessPlanEntry struct {
	Content  string `json:"content"`
	Status   string `json:"status,omitempty"`
	Priority string `json:"priority,omitempty"`
}

func (e *HarnessPlanEvent) GetSessionID() string { return e.SessionID }

func HarnessPlan(sessionID, agentName string, plan []harness.PlanEntry) Event {
	entries := make([]HarnessPlanEntry, len(plan))
	for i, p := range plan {
		entries[i] = HarnessPlanEntry{Content: p.Content, Status: p.Status, Priority: p.Priority}
	}
	return &HarnessPlanEvent{Type: "harness_plan", SessionID: sessionID, Entries: entries, AgentContext: newAgentContext(agentName)}
}
