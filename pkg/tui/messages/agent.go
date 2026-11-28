package messages

import "github.com/docker/docker-agent/pkg/runtime"

// Agent messages control agent switching, commands, and model selection.
type (
	OpenAgentPickerMsg struct{}

	NewAgentSessionMsg struct {
		AgentName  string
		WorkingDir string
	}

	// HarnessCommandMsg carries the raw /harness argument.
	HarnessCommandMsg struct{ Argument string }

	// PickHarnessWorkingDirMsg chooses a workspace for a new harness tab.
	PickHarnessWorkingDirMsg struct{ AgentName string }

	// SpawnHarnessChildMsg starts a harness as a child of the active session
	// and opens its canonical view. An empty Task leaves the child idle.
	// ChildName is the parent's display name (alias) to bind; empty uses the
	// first unambiguous one.
	SpawnHarnessChildMsg struct {
		AgentName string
		ChildName string
		Task      string
	}

	// SwitchAgentMsg switches to a different agent.
	SwitchAgentMsg struct{ AgentName string }

	// ShowAgentDetailsMsg opens the read-only agent-details dialog for the
	// named agent (right-clicking or Ctrl+clicking any agent).
	// SessionID, when set, selects that session's usage and cost (a subagent row);
	// empty keeps the agent-name fallback for agent cards.
	ShowAgentDetailsMsg struct {
		AgentName string
		SessionID string
	}

	// AgentCommandMsg sends a command to the agent.
	AgentCommandMsg struct{ Command string }

	// OpenModelPickerMsg opens the model picker dialog.
	OpenModelPickerMsg struct{}

	// ModelPickerLoadedMsg carries choices discovered off the Update path.
	ModelPickerLoadedMsg struct {
		Models     []runtime.ModelChoice
		SessionID  string
		Generation uint64
		Err        error
	}

	// RefreshModelPickerMsg forces a refresh of model discovery and reopens
	// the model picker with the updated choices.
	RefreshModelPickerMsg struct{ Query string }

	// ModelPickerRefreshedMsg carries the asynchronously refreshed choices.
	ModelPickerRefreshedMsg struct {
		SessionID        string
		Generation       uint64
		Models           []runtime.ModelChoice
		Query            string
		Err              error
		CatalogRefreshed bool
	}

	// ChangeModelMsg changes the model for the current agent.
	ChangeModelMsg struct{ ModelRef string }

	// SetThinkingLevelMsg sets the reasoning-effort level of the current
	// agent's model (/effort command). An empty Level shows usage.
	SetThinkingLevelMsg struct{ Level string }

	// CycleThinkingLevelMsg is a projection-scoped footer action. The root
	// stamps RouteGeneration at emission; components never guess generations.
	CycleThinkingLevelMsg struct {
		SessionID         string
		AgentName         string
		ModelRef          string
		DisplayedModelRef string
		RouteGeneration   uint64
	}
)
