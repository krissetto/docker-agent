package service

import (
	"errors"
	"slices"
	"strings"

	"github.com/docker/docker-agent/pkg/runtime"
)

// HarnessUsage is the shared /harness grammar of the full and lean TUIs.
const HarnessUsage = "Usage: /harness [name] | /harness new <name> [dir] | /harness switch <name> | /harness spawn <name> [task]"

// HarnessOption is one harness-backed agent of the active session's roster.
// The roster is published by the session's own source, so a remote view only
// offers that server's harnesses and a local view only local ones.
type HarnessOption struct {
	Agent   runtime.AgentDetails
	Current bool
	// Child reports that the current agent may spawn this harness as a child.
	// ChildName is the display name (alias or agent name) bound on spawn; the
	// runtime resolves display names first, so only names unique among the
	// current agent's targets are offered in ChildNames.
	Child      bool
	ChildName  string
	ChildNames []string
	// ChildConflict marks a declared target whose every name is ambiguous.
	ChildConflict bool
}

// Alias returns the bound child alias when it differs from the agent name.
func (o HarnessOption) Alias() string {
	if o.ChildName == o.Agent.Name {
		return ""
	}
	return o.ChildName
}

// Aliases lists every spawnable alias that differs from the agent name.
func (o HarnessOption) Aliases() []string {
	var aliases []string
	for _, name := range o.ChildNames {
		if name != o.Agent.Name {
			aliases = append(aliases, name)
		}
	}
	return aliases
}

// HarnessOptions lists the harness agents of a roster in roster order.
func HarnessOptions(agents []runtime.AgentDetails, current string) []HarnessOption {
	var parent runtime.AgentDetails
	for _, a := range agents {
		if a.Name == current {
			parent = a
			break
		}
	}
	uses := map[string]int{}
	for _, target := range parent.SubagentTargets {
		uses[target.DisplayName()]++
	}
	var options []HarnessOption
	for _, a := range agents {
		if a.Harness == "" {
			continue
		}
		option := HarnessOption{Agent: a, Current: a.Name == current}
		for _, target := range parent.SubagentTargets {
			if target.Agent != a.Name {
				continue
			}
			if name := target.DisplayName(); uses[name] == 1 {
				option.ChildNames = append(option.ChildNames, name)
			} else {
				option.ChildConflict = true
			}
		}
		if len(option.ChildNames) > 0 {
			option.Child, option.ChildName, option.ChildConflict = true, option.ChildNames[0], false
		}
		options = append(options, option)
	}
	return options
}

// HarnessOptions lists the harness agents of this session's roster.
func (s *SessionState) HarnessOptions() []HarnessOption {
	if s == nil {
		return nil
	}
	return HarnessOptions(s.availableAgents, s.currentAgentName)
}

// FindHarness resolves an exact agent name or child alias; names are never
// prefix-matched so typed commands cannot target an unexpected harness. A
// matched alias becomes the bound ChildName.
func FindHarness(options []HarnessOption, name string) (HarnessOption, bool) {
	if name == "" {
		return HarnessOption{}, false
	}
	for _, o := range options {
		if o.Agent.Name == name {
			return o, true
		}
	}
	for _, o := range options {
		if slices.Contains(o.Aliases(), name) {
			o.ChildName = name
			return o, true
		}
	}
	return HarnessOption{}, false
}

// HarnessAction is the operation requested by /harness.
type HarnessAction int

const (
	// HarnessPick opens the picker, preselecting Name when set.
	HarnessPick HarnessAction = iota
	// HarnessNew opens Name in a new tab, in Arg or the current directory.
	HarnessNew
	// HarnessSwitch continues the current conversation with Name.
	HarnessSwitch
	// HarnessSpawn starts Name as a child of the current session with task Arg.
	HarnessSpawn
)

// HarnessRequest is a parsed /harness argument.
type HarnessRequest struct {
	Action HarnessAction
	Name   string
	Arg    string
}

// ParseHarnessArgs parses the text after /harness.
func ParseHarnessArgs(arg string) (HarnessRequest, error) {
	verb, rest := cutField(arg)
	if verb == "" {
		return HarnessRequest{Action: HarnessPick}, nil
	}
	actions := map[string]HarnessAction{"new": HarnessNew, "switch": HarnessSwitch, "spawn": HarnessSpawn}
	action, ok := actions[verb]
	if !ok {
		if rest != "" {
			return HarnessRequest{}, errors.New(HarnessUsage)
		}
		return HarnessRequest{Action: HarnessPick, Name: verb}, nil
	}
	name, rest := cutField(rest)
	if name == "" || (action == HarnessSwitch && rest != "") {
		return HarnessRequest{}, errors.New(HarnessUsage)
	}
	return HarnessRequest{Action: action, Name: name, Arg: rest}, nil
}

func cutField(s string) (field, rest string) {
	field, rest, _ = strings.Cut(strings.TrimSpace(s), " ")
	return field, strings.TrimSpace(rest)
}

// HarnessPlanProgress counts completed entries of a harness-reported plan.
func HarnessPlanProgress(entries []runtime.HarnessPlanEntry) (done, total int) {
	for _, e := range entries {
		if e.Status == "completed" {
			done++
		}
	}
	return done, len(entries)
}

// HarnessPlanLines renders a read-only harness plan, one entry per line.
func HarnessPlanLines(entries []runtime.HarnessPlanEntry) []string {
	lines := make([]string, 0, len(entries))
	for _, e := range entries {
		marker := "○"
		switch e.Status {
		case "completed":
			marker = "✓"
		case "in_progress":
			marker = "▸"
		}
		line := marker + " " + strings.Join(strings.Fields(e.Content), " ")
		if e.Priority == "high" {
			line += " (high)"
		}
		lines = append(lines, line)
	}
	return lines
}
