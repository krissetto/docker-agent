package codingharness

import (
	"fmt"
	"slices"
	"strings"

	"github.com/docker/docker-agent/pkg/config/latest"
)

const TypeACP = "acp"

// acpCommandSpec is the resolved executable and argument list for an ACP agent.
type acpCommandSpec struct {
	Name    string
	Command string
	Args    []string
}

type acpPresetDef struct {
	command string
	args    []string
}

// acpPresets maps each preset in latest.ACPPresetNames() to its deterministic
// local CLI invocation. No preset ever performs automatic downloads or installs.
var acpPresets = map[string]acpPresetDef{
	"codex":       {command: "codex-acp"},
	"claude-code": {command: "claude-agent-acp"},
	"opencode":    {command: "opencode", args: []string{"acp"}},
	"gemini":      {command: "gemini", args: []string{"--experimental-acp"}},
}

func resolveACPCommand(cfg *latest.HarnessConfig) (acpCommandSpec, error) {
	if err := cfg.ValidateACP(); err != nil {
		return acpCommandSpec{}, err
	}

	if cfg.Command != "" {
		return acpCommandSpec{
			Name:    cfg.Identity(),
			Command: cfg.Command,
			Args:    slices.Clone(cfg.Args),
		}, nil
	}

	def, ok := acpPresets[cfg.Preset]
	if !ok {
		return acpCommandSpec{}, fmt.Errorf("unknown ACP preset %q (supported: %s)", cfg.Preset, strings.Join(latest.ACPPresetNames(), ", "))
	}

	return acpCommandSpec{
		Name:    cfg.Identity(),
		Command: def.command,
		Args:    slices.Clone(def.args),
	}, nil
}
