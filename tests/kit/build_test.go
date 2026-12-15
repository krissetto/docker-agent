package kit_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Resolve checkout assets before a test changes into its isolated workspace.
// Go runs this package from tests/kit, regardless of the caller's directory.
func repositoryPath(t *testing.T, parts ...string) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join(append([]string{"..", ".."}, parts...)...))
	require.NoError(t, err)
	return path
}

func kitPath(t *testing.T, name string) string {
	t.Helper()
	return repositoryPath(t, "kit", name)
}

func TestKitBuildInputIsolation(t *testing.T) {
	raw, err := os.ReadFile(kitPath(t, "async-agent.dockerfile.dockerignore"))
	require.NoError(t, err)
	var rules []string
	for line := range strings.SplitSeq(string(raw), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			rules = append(rules, line)
		}
	}
	// Deny by default, then allow only compilation inputs and runtime assets.
	// An explicit allowlist guards against accidentally including credentials,
	// databases, docs, test fixtures or unrelated untracked workspace files.
	assert.Equal(t, []string{
		"**",
		"!go.mod", "!go.sum", "!main.go", "!cmd/**/*.go", "!pkg/**/*.go",
		"!pkg/app/export/export.css", "!pkg/app/export/export.html", "!pkg/app/export/export.js",
		"!pkg/chatserver/openapi.json",
		"!pkg/compaction/prompts/compaction-system.txt", "!pkg/compaction/prompts/compaction-user.txt",
		"!pkg/config/sources/builtin-agents/*.yaml", "!pkg/creator/instructions.txt",
		"!pkg/evaluation/Dockerfile.template", "!pkg/evaluation/Dockerfile.custom.template",
		"!pkg/model/provider/catalog/providers.json",
		"!pkg/modelsdev/snapshot.json", "!pkg/modelsdev/snapshot_date.txt",
		"!pkg/safety/safety_patterns.json", "!pkg/tools/builtin/mcpcatalog/servers.json",
		"!pkg/tui/styles/themes/*.yaml",
		"!kit/acp.sh", "!kit/start.sh", "!kit/git-signing.sh", "!kit/launch.sh", "!kit/hackerspace.yaml", "!kit/user-config.yaml", "!kit/context-hooks.yaml",
		"**/*_test.go", "**/testdata/**", "**/fixtures/**",
	}, rules)
}

func TestKitDefaultTheme(t *testing.T) {
	raw, err := os.ReadFile(kitPath(t, "user-config.yaml"))
	require.NoError(t, err)
	var config struct {
		Settings struct {
			Theme string `yaml:"theme"`
		} `yaml:"settings"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &config))
	assert.Equal(t, "docker-next-dark", config.Settings.Theme)
}

func TestKitDockerfileACPEntrypointAndDefaults(t *testing.T) {
	raw, err := os.ReadFile(kitPath(t, "async-agent.dockerfile"))
	require.NoError(t, err)
	dockerfile := string(raw)
	for _, want := range []string{
		"COPY --chmod=0755 kit/acp.sh /opt/async-agent/acp.sh",
		"ASYNC_AGENT_KIT_TEAM=auto",
		"ASYNC_AGENT_KIT_STATE_DIR=/home/agent/.cagent/managed-api",
		`ENTRYPOINT ["/opt/async-agent/launch.sh"]`,
	} {
		assert.Contains(t, dockerfile, want)
	}
}

func TestKitDefaultDevelopmentTools(t *testing.T) {
	raw, err := os.ReadFile(kitPath(t, "async-agent.dockerfile"))
	require.NoError(t, err)
	stages, runtime, ok := strings.Cut(string(raw), " AS runtime\n")
	require.True(t, ok)
	// Runtime toolchains must be built for the sandbox, not the Buildx host.
	assert.Contains(t, stages, "\nFROM golang:${GO_VERSION}-trixie AS go-tools\n")
	assert.Contains(t, stages, "\nFROM python:${PYTHON_VERSION}-slim-trixie AS python-tools\n")
	assert.Contains(t, stages, "\nFROM ghcr.io/astral-sh/uv:${UV_VERSION} AS uv-tools\n")
	for _, want := range []string{
		"COPY --from=uv-tools /uv /uvx /usr/local/bin/", "uv --version", "uvx --version",
		"gcc libc6-dev", "COPY --from=go-tools /usr/local/go/ /usr/local/go/",
		"COPY --from=python-tools /usr/local/ /usr/local/", "/usr/local/go/bin:/usr/local/bin:",
		"go env GOVERSION", "python3 --version", "python3 -m pip --version", "gcc -x c",
	} {
		assert.Contains(t, runtime, want)
	}
}
