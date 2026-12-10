package kit_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestACPLauncherTeamAndWorkingDir(t *testing.T) {
	home, workspace := kitScriptFixture(t, "acp.sh")
	require.NoError(t, os.WriteFile(filepath.Join(home, "hackerspace.yaml"), []byte("agents: {}"), 0600))
	for _, name := range []string{"team.yaml", "team with spaces.yaml", "team\n$(touch INJECTED);*.yaml"} {
		require.NoError(t, os.WriteFile(filepath.Join(workspace, name), []byte("agents: {}"), 0600))
	}
	subdir := filepath.Join(workspace, "sub with spaces")
	require.NoError(t, os.Mkdir(subdir, 0700))
	alias := filepath.Join(home, "workspace-alias")
	require.NoError(t, os.Symlink(workspace, alias))

	for _, tc := range []struct {
		name         string
		dir          string
		workspaceEnv string
		team         string
		expectedTeam string
	}{
		{
			name:         "trailing slash WORKSPACE_DIR normalized and metacharacter team safe",
			dir:          workspace,
			workspaceEnv: workspace + "/",
			team:         "team\n$(touch INJECTED);*.yaml",
			expectedTeam: filepath.Join(workspace, "team\n$(touch INJECTED);*.yaml"),
		},
		{
			name:         "subdirectory PWD preserved while team resolves against WORKSPACE_DIR",
			dir:          subdir,
			workspaceEnv: workspace,
			team:         "team with spaces.yaml",
			expectedTeam: filepath.Join(workspace, "team with spaces.yaml"),
		},
		{
			name:         "symlinked WORKSPACE_DIR normalized to physical path",
			dir:          subdir,
			workspaceEnv: alias,
			team:         "team.yaml",
			expectedTeam: filepath.Join(workspace, "team.yaml"),
		},
		{
			name:         "absolute team preserved",
			dir:          subdir,
			workspaceEnv: workspace,
			team:         filepath.Join(workspace, "team.yaml"),
			expectedTeam: filepath.Join(workspace, "team.yaml"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "/bin/sh", filepath.Join(home, "acp.sh"))
			cmd.Dir = tc.dir
			cmd.Env = append(os.Environ(),
				"WORKSPACE_DIR="+tc.workspaceEnv,
				"ASYNC_AGENT_KIT_STATE_DIR="+home+"/private",
				"ASYNC_AGENT_KIT_TEAM="+tc.team,
				"CDPATH="+home,
			)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			require.NoError(t, cmd.Run(), stderr.String())
			assert.Empty(t, stderr.String())
			assert.Equal(t, []string{
				tc.dir,
				"serve", "acp",
				"--managed-api", "--managed-api-attach",
				"--managed-api-state-dir", home + "/private",
				"--working-dir", tc.dir,
				tc.expectedTeam,
			}, strings.Split(strings.TrimSuffix(stdout.String(), "\x00"), "\x00"))
			assert.NoFileExists(t, filepath.Join(workspace, "INJECTED"))
			assert.NoFileExists(t, filepath.Join(subdir, "INJECTED"))
		})
	}

	// Workspace hackerspace.yaml takes precedence over bundled team for auto.
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "hackerspace.yaml"), []byte("agents: {}"), 0600))
	cmd := exec.CommandContext(t.Context(), "/bin/sh", filepath.Join(home, "acp.sh"))
	cmd.Dir = subdir
	cmd.Env = append(os.Environ(),
		"WORKSPACE_DIR="+workspace+"/",
		"ASYNC_AGENT_KIT_STATE_DIR="+home+"/private",
		"ASYNC_AGENT_KIT_TEAM=auto",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	assert.Equal(t, []string{
		subdir,
		"serve", "acp",
		"--managed-api", "--managed-api-attach",
		"--managed-api-state-dir", home + "/private",
		"--working-dir", subdir,
		filepath.Join(workspace, "hackerspace.yaml"),
	}, strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"))
}

func TestACPLauncherRejectionsAndEnvironment(t *testing.T) {
	home, workspace := kitScriptFixture(t, "acp.sh")
	require.NoError(t, os.WriteFile(filepath.Join(home, "hackerspace.yaml"), []byte("agents: {}"), 0600))
	outside := filepath.Join(home, "outside")
	require.NoError(t, os.Mkdir(outside, 0700))
	symlinkEscape := filepath.Join(workspace, "escape")
	require.NoError(t, os.Symlink(outside, symlinkEscape))

	for _, tc := range []struct {
		name     string
		dir      string
		stateDir string
		team     string
		wantErr  string
	}{
		{"working dir outside workspace", outside, home + "/private", "auto", "outside workspace"},
		{"symlink escape outside workspace", symlinkEscape, home + "/private", "auto", "outside workspace"},
		{"missing team file", workspace, home + "/private", "missing.yaml", "team file is not a readable regular file"},
		{"missing state dir", workspace, "", "auto", "missing creation-time state directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "/bin/sh", filepath.Join(home, "acp.sh"))
			cmd.Dir = tc.dir
			cmd.Env = append(os.Environ(),
				"WORKSPACE_DIR="+workspace,
				"ASYNC_AGENT_KIT_STATE_DIR="+tc.stateDir,
				"ASYNC_AGENT_KIT_TEAM="+tc.team,
			)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			err := cmd.Run()
			require.Error(t, err)
			assert.Empty(t, stdout.String(), "ACP stdout must stay clean on launcher failure")
			assert.Contains(t, stderr.String(), tc.wantErr)
		})
	}

	t.Run("overrides telemetry and update env", func(t *testing.T) {
		stub := "#!/bin/sh\nprintf '%s\\0' \"$DOCKER_AGENT_AUTO_UPDATE\" \"$DOCKER_AGENT_NO_TOUR\" \"$DOCKER_AGENT_HIDE_TELEMETRY_BANNER\" \"$TELEMETRY_ENABLED\"\nexit 23\n"
		require.NoError(t, os.WriteFile(filepath.Join(home, "docker-agent"), []byte(stub), 0700))
		cmd := exec.CommandContext(t.Context(), "/bin/sh", filepath.Join(home, "acp.sh"))
		cmd.Dir = workspace
		cmd.Env = append(os.Environ(),
			"WORKSPACE_DIR="+workspace,
			"ASYNC_AGENT_KIT_STATE_DIR="+home+"/private",
			"ASYNC_AGENT_KIT_TEAM=auto",
			"DOCKER_AGENT_AUTO_UPDATE=1",
			"TELEMETRY_ENABLED=true",
		)
		out, err := cmd.CombinedOutput()
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr, string(out))
		assert.Equal(t, 23, exitErr.ExitCode())
		assert.Equal(t, "0\x001\x001\x00false\x00", string(out))
	})
}
