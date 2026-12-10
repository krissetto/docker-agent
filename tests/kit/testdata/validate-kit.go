//go:build ignore

// Real v3.0.0-m.13 sandboxlib/kit loader + spec composition + daemon kitlaunch.Build validator.
// Run via: go -C "$SANDBOXES_DIR" run -mod=vendor /abs/path/to/tests/kit/testdata/validate-kit.go /abs/path/to/kit
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/docker/sandbox-kit-spec/v3/spec"
	"github.com/docker/sandboxes/sandboxd/pkg/backend/runtime/kitlaunch"
	sbxkit "github.com/docker/sandboxes/sandboxlib/kit"
)

const pinnedModulesLine = "# github.com/docker/sandbox-kit-spec/v3 v3.0.0-m.13"

func must(err error, msg string) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", msg, err)
		os.Exit(1)
	}
}

func check(cond bool, format string, args ...any) {
	if !cond {
		fmt.Fprintf(os.Stderr, format+"\n", args...)
		os.Exit(1)
	}
}

func expandPublished(publishedRaw []byte, createArgs map[string]string) *spec.Descriptor {
	published, err := spec.Decode(publishedRaw)
	must(err, "spec.Decode published")
	_, err = spec.ValidatePublished(publishedRaw, published)
	must(err, "spec.ValidatePublished")

	resolvedCreate, err := spec.ResolveArgs(published.Args, createArgs)
	must(err, "spec.ResolveArgs create")
	effectiveRaw, err := spec.ExpandCreateArgs(publishedRaw, published.Args, resolvedCreate)
	must(err, "spec.ExpandCreateArgs")
	effective, err := spec.Decode(effectiveRaw)
	must(err, "spec.Decode effective")

	env := make(map[string]string)
	for name, arg := range published.Args {
		if arg.Env != "" {
			env[arg.Env] = resolvedCreate[name]
		}
	}
	effective, err = spec.ExpandEnvironment(effective, env)
	must(err, "spec.ExpandEnvironment")
	checkEffective(effective)
	return effective
}

func checkEffective(d *spec.Descriptor) {
	raw, err := json.Marshal(d)
	must(err, "encode effective descriptor")
	_, err = spec.ValidateEffective(raw, d)
	must(err, "spec.ValidateEffective")
}

func main() {
	check(len(os.Args) == 2, "usage: validate-kit.go <kit-dir>")
	kitDir := os.Args[1]

	// Ensure we are running against a sandboxes checkout pinned to v3.0.0-m.13.
	modulesTxt, err := os.ReadFile("vendor/modules.txt")
	must(err, "read vendor/modules.txt")
	check(strings.Contains(string(modulesTxt), pinnedModulesLine+"\n"),
		"sandboxes vendor/modules.txt does not pin %q", pinnedModulesLine)

	// Load workload through real sandboxlib/kit source detection + recipe reader.
	workloadSrc, ok, err := sbxkit.DetectV3SourceKit(kitDir)
	must(err, "kit.DetectV3SourceKit(workload)")
	check(ok, "kit.DetectV3SourceKit did not detect workload in %s", kitDir)
	check(!sbxkit.DeclarationOnlyV3(workloadSrc), "workload should not be declaration-only")
	recipe, err := sbxkit.ReadV3SourceRecipe(workloadSrc, nil)
	must(err, "kit.ReadV3SourceRecipe(workload)")
	check(recipe.Syntax == "docker/sandbox-kit:3.0.0-m.13@sha256:922fd778877714b2353de978c4993b81fe2e1908793630205eedbd7229ca0a1f", "unexpected workload recipe syntax %q", recipe.Syntax)
	check(!recipe.Set, "workload recipe should not be a set")

	workloadRaw, err := os.ReadFile(workloadSrc.DescriptorPath)
	must(err, "read async-agent.yaml")
	authored, err := spec.Decode(workloadRaw)
	must(err, "spec.Decode workload")
	_, err = spec.ValidateDeclarations(workloadRaw, authored)
	must(err, "spec.ValidateDeclarations workload")
	buildDecls := make(map[string]spec.Arg)
	for name, arg := range authored.Args {
		if arg.BuildArg != "" {
			buildDecls[name] = arg
		}
	}
	resolvedBuild, err := spec.ResolveArgs(buildDecls, nil)
	must(err, "spec.ResolveArgs workload build")
	workloadPublishedRaw, err := spec.ExpandBuildArgs(workloadRaw, authored.Args, resolvedBuild)
	must(err, "spec.ExpandBuildArgs workload")

	// Expand workload with non-default team and stateDir overrides to guard against hardcoding.
	const (
		customTeam     = "/custom/team.yaml"
		customStateDir = "/custom/managed-api"
	)
	workload := expandPublished(workloadPublishedRaw, map[string]string{
		"team":     customTeam,
		"stateDir": customStateDir,
	})
	check(workload.Kind == spec.KindWorkload, "expected workload kind, got %q", workload.Kind)

	// Load all 5 opt-ins through real sandboxlib/kit DetectV3SourceKit + BuildDeclarationOnlyV3.
	optInArgs := map[string]map[string]string{
		"docker-auth":    {"registry": "ghcr.io"},
		"dockerd":        nil,
		"host-port":      {"hostPort": "5432", "guestPort": "15432"},
		"open-url":       nil,
		"retained-state": nil,
	}
	entries, err := os.ReadDir(filepath.Join(kitDir, "opt-ins"))
	must(err, "read opt-ins")
	var names []string
	mixins := make(map[string]*spec.Descriptor)
	publishedMixins := make(map[string][]byte)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		names = append(names, name)
		optDir := filepath.Join(kitDir, "opt-ins", name)
		src, detected, err := sbxkit.DetectV3SourceKit(optDir)
		must(err, "kit.DetectV3SourceKit("+name+")")
		check(detected, "kit.DetectV3SourceKit did not detect opt-in %s", name)
		check(sbxkit.DeclarationOnlyV3(src), "opt-in %s should be declaration-only", name)
		build, _, err := sbxkit.BuildDeclarationOnlyV3(src, "0123456789ab", nil, "test")
		must(err, "kit.BuildDeclarationOnlyV3("+name+")")
		publishedMixins[name] = build.Descriptor
		args, known := optInArgs[name]
		check(known, "unrecognized opt-in %q", name)
		eff := expandPublished(build.Descriptor, args)
		check(eff.Kind == spec.KindMixin, "opt-in %s: expected mixin, got %q", name, eff.Kind)
		mixins[name] = eff
	}
	check(len(names) == len(optInArgs), "expected %d opt-ins, got %d", len(optInArgs), len(names))

	// Reconcile all 2^N subsets with real spec.Compose.
	for mask := 0; mask < (1 << len(names)); mask++ {
		contribs := []spec.Contribution{{Reference: "docker.io/local/async-agent:test", Descriptor: workload}}
		chosen := make(map[string]bool)
		for i, name := range names {
			if mask&(1<<i) != 0 {
				chosen[name] = true
				contribs = append(contribs, spec.Contribution{
					Reference:  "docker.io/local/async-agent-" + name + ":test",
					Descriptor: mixins[name],
				})
			}
		}
		merged, err := spec.Compose(contribs)
		must(err, fmt.Sprintf("spec.Compose subset %v", chosen))
		checkEffective(merged)

		var dockerdCaps []spec.Capability
		var ctxV2, ctxV1 int
		var hasGhcr bool
		for _, c := range merged.Capabilities {
			switch c.Type {
			case spec.CapabilityDockerd:
				dockerdCaps = append(dockerdCaps, c)
			case spec.CapabilityAgentContextV2:
				ctxV2++
			case spec.CapabilityAgentContext:
				ctxV1++
			case spec.CapabilityNetworkPolicy:
				var np spec.PhasedNetwork
				must(spec.DecodeCapabilityConfig(c, &np), "decode network-policy")
				if np.Runtime != nil && slices.Contains(np.Runtime.Allow, "ghcr.io:443") {
					hasGhcr = true
				}
			}
		}
		check(len(dockerdCaps) == 1, "subset %v: expected 1 dockerd@1, got %d", chosen, len(dockerdCaps))
		check(dockerdCaps[0].Config["autoStart"] == true, "subset %v lost dockerd autoStart", chosen)
		check(dockerdCaps[0].Optional == !chosen["dockerd"], "subset %v: dockerd optional=%v, want %v", chosen, dockerdCaps[0].Optional, !chosen["dockerd"])
		check(hasGhcr == chosen["docker-auth"], "subset %v: ghcr.io:443=%v, want %v", chosen, hasGhcr, chosen["docker-auth"])
		check(ctxV2 == 1 && ctxV1 == 0, "subset %v: expected 1 agent-context@2 and 0 @1, got %d/%d", chosen, ctxV2, ctxV1)
	}

	// Compare an invalid argument with a value that passes the pattern but is
	// forbidden by the effective capability (the latter must fail after expansion).
	authRaw := publishedMixins["docker-auth"]
	authD, err := spec.Decode(authRaw)
	must(err, "decode published docker-auth")
	_, err = spec.ResolveArgs(authD.Args, nil)
	check(err != nil, "expected missing docker-auth registry to fail")
	for _, host := range []string{"127.0.0.1", strings.Repeat("a.", 128) + "io"} {
		values, err := spec.ResolveArgs(authD.Args, map[string]string{"registry": host})
		must(err, "resolve syntactically valid registry arg")
		raw, err := spec.ExpandCreateArgs(authRaw, authD.Args, values)
		must(err, "expand registry arg")
		eff, err := spec.Decode(raw)
		must(err, "decode registry descriptor")
		_, err = spec.ValidateEffective(raw, eff)
		check(err != nil, "effective docker-auth accepted invalid registry %q", host)
	}
	hpD, err := spec.Decode(publishedMixins["host-port"])
	must(err, "decode published host-port")
	for _, bad := range []map[string]string{nil, {"hostPort": "65536", "guestPort": "5432"}} {
		_, err := spec.ResolveArgs(hpD.Args, bad)
		check(err != nil, "expected host-port %v to fail", bad)
	}

	v1Ctx, err := spec.Decode([]byte("schemaVersion: \"3\"\nkind: mixin\ncapabilities:\n  - type: com.docker.sandbox/agent-context@1\n    config:\n      content: legacy\n"))
	must(err, "decode v1Ctx")
	_, err = spec.Compose([]spec.Contribution{
		{Reference: "docker.io/local/async-agent:test", Descriptor: workload},
		{Reference: "docker.io/local/legacy:test", Descriptor: v1Ctx},
	})
	check(err != nil, "expected mixed agent-context@1 and @2 compose to fail")

	// Test the declaration after the actual runtime selector has kept (or skipped)
	// optional capabilities, not just against the authored YAML.
	selected, err := spec.SelectCapabilities(context.Background(), "kagent", workload, sbxkit.RuntimeCapabilitySelector())
	must(err, "select workload for Runtime")
	agents, err := spec.ACPsOf(selected.Capabilities)
	must(err, "read selected ACP declarations")
	check(len(agents) == 1, "expected one selected ACP agent, got %d", len(agents))
	a := agents[0]
	check(a.Optional && spec.ACPProtocolVersion(a.ACP) == 1, "expected optional ACP v1 agent")
	const providesName = "async-agent-kit"
	check(slices.Contains(workload.Provides, providesName+"@"+workload.Version), "missing versioned async-agent-kit provide")
	kitEntries := kitlaunch.Entries{ACP: []spec.ACP{a.ACP}}
	wantArgv := []string{"/opt/async-agent/acp.sh"}
	wantEnv := []string{
		"ASYNC_AGENT_KIT_STATE_DIR=" + customStateDir,
		"ASYNC_AGENT_KIT_TEAM=" + customTeam,
	}
	for _, query := range []string{providesName, spec.DefaultCapabilityNamespace + "/" + providesName} {
		execSpec, err := kitlaunch.Build(kitEntries, kitlaunch.Headless, kitlaunch.ACP, kitlaunch.Values{Agent: query})
		must(err, fmt.Sprintf("kitlaunch.Build(%q)", query))
		check(slices.Equal(execSpec.Argv, wantArgv), "query %q: got argv %v, want %v", query, execSpec.Argv, wantArgv)
		check(slices.Equal(execSpec.Env, wantEnv), "query %q: got env %v, want %v", query, execSpec.Env, wantEnv)
		check(!execSpec.TTY, "query %q: expected TTY=false", query)
	}
	_, err = kitlaunch.Build(kitEntries, kitlaunch.Headless, kitlaunch.ACP, kitlaunch.Values{Agent: "no-such-agent"})
	check(errors.Is(err, kitlaunch.ErrUnsupportedVerb), "unknown agent: got %v, want ErrUnsupportedVerb", err)
	_, err = kitlaunch.Build(kitEntries, kitlaunch.Headless, kitlaunch.ACP, kitlaunch.Values{Agent: "   "})
	check(errors.Is(err, kitlaunch.ErrInvalidValue), "blank agent: got %v, want ErrInvalidValue", err)

	fmt.Println("v3.0.0-m.13 sandboxlib/kit loader, 32 compose subsets, negative checks, and daemon kitlaunch.Build passed")
}
