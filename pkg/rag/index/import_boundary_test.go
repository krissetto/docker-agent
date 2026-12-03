package index_test

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIndexIsStdlibOnly(t *testing.T) {
	t.Parallel()

	const indexPkg = "github.com/docker/docker-agent/pkg/rag/index"
	cmd := exec.CommandContext(
		t.Context(),
		"go", "list", "-deps", "-f", `{{if not .Standard}}{{.ImportPath}}{{end}}`, indexPkg,
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "go list -deps failed: %s", string(out))

	var nonStd []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line == indexPkg {
			continue
		}
		nonStd = append(nonStd, line)
	}
	assert.Empty(t, nonStd, "pkg/rag/index must only depend on Go stdlib, found: %v", nonStd)
}

func TestImportBoundaries(t *testing.T) {
	t.Parallel()

	forbiddenPrefixes := []string{
		"github.com/docker/docker-agent/pkg/rag/treesitter",
		"github.com/docker/docker-agent/pkg/rag/strategy",
		"github.com/docker/docker-agent/pkg/rag/embed",
		"github.com/docker/docker-agent/pkg/rag/rerank",
		"github.com/docker/docker-agent/pkg/model/provider",
		"github.com/docker/docker-agent/pkg/fsx",
		"github.com/docker/docker-agent/pkg/config",
		"github.com/docker/docker-agent/pkg/runtime",
		"github.com/docker/docker-agent/pkg/session",
		"github.com/docker/docker-agent/pkg/agent",
		"github.com/docker/docker-agent/pkg/teamloader",
		"github.com/docker/docker-agent/pkg/tui",
		"github.com/docker/docker-agent/pkg/gitreview",
		"github.com/smacker/go-tree-sitter",
	}

	packages := []string{
		"github.com/docker/docker-agent/pkg/rag/index",
		"github.com/docker/docker-agent/pkg/rag/index/sqlite",
		"github.com/docker/docker-agent/pkg/rag/fusion",
	}

	for _, pkg := range packages {
		t.Run(pkg, func(t *testing.T) {
			t.Parallel()

			cmd := exec.CommandContext(t.Context(), "go", "list", "-f", `{{join .Deps "\n"}}`, pkg)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "go list failed for %s: %s", pkg, string(out))

			for dep := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
				for _, forbidden := range forbiddenPrefixes {
					assert.Falsef(t,
						dep == forbidden || strings.HasPrefix(dep, forbidden+"/"),
						"package %s has forbidden transitive dependency %s (matched %s)",
						pkg, dep, forbidden,
					)
				}
			}
		})
	}
}
