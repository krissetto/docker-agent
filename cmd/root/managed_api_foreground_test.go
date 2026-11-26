//go:build darwin || linux

package root

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
)

func TestForegroundManagedAPIAndAttach(t *testing.T) {
	home := isolateSessionsList(t)
	// A Kit sandbox shell binds its state dir at creation; inherited bindings would
	// make the attach guard reject this test's explicit state base before it runs.
	t.Setenv("WORKSPACE_DIR", "")
	t.Setenv("ASYNC_AGENT_KIT_STATE_DIR", "")
	workspace, err := managedWorkspace(filepath.Join(home))
	require.NoError(t, err)
	base := filepath.Join(t.TempDir(), "private")
	team := filepath.Join(workspace, "team.yaml")
	require.NoError(t, os.WriteFile(team, []byte("agents:\n  root:\n    model: openai/offline-test\n    instruction: original\n  worker:\n    model: anthropic/offline-test\n"), 0o600))
	dir, err := managedStateDir(base, workspace)
	require.NoError(t, err)
	start := func() (context.CancelFunc, <-chan error) {
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		f := &apiFlags{managedAPI: true, managedAPIStateDir: base, modelOverrides: []string{"openai/creation-model"}, runConfig: config.RuntimeConfig{Config: config.Config{WorkingDir: workspace}}, maxRequestSize: 1 << 20}
		cmd := &cobra.Command{}
		cmd.SetContext(ctx)
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		go func() { result <- f.runAPICommand(cmd, []string{team}) }()
		return cancel, result
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	stop, result := start()
	t.Cleanup(stop)
	d, err := attachManagedAPI(ctx, dir)
	require.NoError(t, err)
	assert.Equal(t, os.Getpid(), d.PID, "foreground process itself owns the API")
	m, err := managedReadManifest(dir)
	require.NoError(t, err)
	assert.Equal(t, []string{"openai/creation-model"}, m.Startup().ModelOverrides)
	assert.Equal(t, workspace, m.Startup().Workspace)
	assert.Equal(t, team, m.Startup().SourceKey)
	entries, err := filepath.Glob(filepath.Join(dir, "candidate-*"))
	require.NoError(t, err)
	assert.Empty(t, entries, "foreground startup has no manifest rendezvous")
	f := &runExecFlags{managedAPI: true, managedAPIAttach: true, managedAPIStateDir: base, runConfig: config.RuntimeConfig{Config: config.Config{WorkingDir: workspace}}}
	source, err := f.bootstrapManagedAPI(ctx, "not-a-real-source")
	require.NoError(t, err, "attach uses committed source, never resolves a client team")
	assert.Equal(t, team, source)
	assert.Equal(t, d.Address, f.remoteAddress)
	ids, err := attachedManagedSessionIDs(ctx, base, workspace)
	require.NoError(t, err)
	assert.Empty(t, ids, "catalog and readiness do not create sessions or providers")
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, d.Address+"/api/v2/server", nil)
	require.NoError(t, err)
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	_ = response.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, response.StatusCode)
	list := newSessionsListCmd()
	var listed bytes.Buffer
	list.SetOut(&listed)
	list.SetArgs([]string{"--managed-api", "--managed-api-attach", "--working-dir", workspace, "--managed-api-state-dir", base, "--quiet"})
	require.NoError(t, list.ExecuteContext(ctx))
	assert.Empty(t, listed.String())
	t.Setenv("WORKSPACE_DIR", workspace)
	t.Setenv("ASYNC_AGENT_KIT_STATE_DIR", base)
	subdir := filepath.Join(workspace, "subdirectory with spaces")
	require.NoError(t, os.Mkdir(subdir, 0o700))
	for _, root := range []string{"", ".", subdir} {
		t.Chdir(subdir)
		clientFlags := &runExecFlags{managedAPI: true, managedAPIAttach: true, managedAPIStateDir: base, runConfig: config.RuntimeConfig{Config: config.Config{WorkingDir: root}}}
		attachedSource, err := clientFlags.bootstrapManagedAPI(ctx, "not-a-real-source")
		require.NoError(t, err)
		assert.Equal(t, team, attachedSource)
		assert.Equal(t, d.Address, clientFlags.remoteAddress)
		assert.Equal(t, subdir, clientFlags.remoteWorkingDir)
		request := (&remoteBackend{flags: clientFlags}).CreateSessionRequest("ignored-client-path")
		assert.Equal(t, subdir, request.WorkingDir)
	}
	ids, err = attachedManagedSessionIDs(ctx, base, subdir)
	require.NoError(t, err)
	assert.Empty(t, ids, "listing from a subdirectory discovers the workspace API")
	list = newSessionsListCmd()
	list.SetOut(&listed)
	list.SetArgs([]string{"--managed-api", "--managed-api-attach", "--managed-api-state-dir", base, "--quiet"})
	require.NoError(t, list.ExecuteContext(ctx), "descriptor listing needs no creation-time workspace flag")
	assert.Empty(t, listed.String())
	token, err := managedRead(filepath.Join(dir, "token"))
	require.NoError(t, err)
	second := &apiFlags{managedState: dir, manifest: m}
	_, err = second.prepareManagedDaemon()
	require.ErrorContains(t, err, "already has an owner")
	require.NoError(t, managedProbe(ctx, dir, d, m))
	stop()
	require.NoError(t, <-result)
	absentCtx, absentCancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer absentCancel()
	_, err = attachManagedAPI(absentCtx, dir)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "no daemon was started")
	stop2, result2 := start()
	t.Cleanup(stop2)
	restarted, err := attachManagedAPI(ctx, dir)
	require.NoError(t, err)
	assert.Equal(t, d.Address, restarted.Address)
	assert.NotEqual(t, d.InstanceID, restarted.InstanceID)
	nextToken, err := managedRead(filepath.Join(dir, "token"))
	require.NoError(t, err)
	assert.Equal(t, token, nextToken)
	stop2()
	require.NoError(t, <-result2)
	require.NoError(t, os.WriteFile(team, []byte("agents:\n  root:\n    model: openai/changed\n"), 0o600))
	changed := &apiFlags{managedAPI: true, managedAPIStateDir: base, modelOverrides: []string{"openai/creation-model"}, runConfig: config.RuntimeConfig{Config: config.Config{WorkingDir: workspace}}}
	require.ErrorContains(t, changed.prepareForegroundManagedAPI(ctx, team), "configuration differs")
	saved, err := managedReadManifest(dir)
	require.NoError(t, err)
	require.NoError(t, managedCompatible(saved, m))
}

func TestManagedAttachMissingHookNeverStarts(t *testing.T) {
	dir, manifest := managedFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Millisecond)
	defer cancel()
	_, err := attachManagedAPI(ctx, dir)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "manifest.json is missing")
	require.ErrorContains(t, err, "/var/log/sbx-kit-startup.log")
	require.ErrorContains(t, err, "did not report a startup result")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "attach creates no token, locks, manifest or database")
	manifestData, err := manifest.Marshal()
	require.NoError(t, err)
	require.NoError(t, managedAtomicWrite(filepath.Join(dir, "manifest.json"), manifestData))
	descriptorCtx, descriptorCancel := context.WithTimeout(t.Context(), 75*time.Millisecond)
	defer descriptorCancel()
	_, err = attachManagedAPI(descriptorCtx, dir)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "did not publish")
	require.ErrorContains(t, err, "server.json")
	require.ErrorContains(t, err, filepath.Join(dir, "server.log"))
	entries, err = os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "manifest.json", entries[0].Name(), "attach creates no descriptor, token or log")
}

func TestManagedAttachCLIRejectsServerChanges(t *testing.T) {
	home := isolateSessionsList(t)
	for _, args := range [][]string{
		{"--model", "openai/changed"},
		{"--flavor", "changed"},
		{"--env-from-file", "changed"},
		{"--models-gateway", "http://changed"},
		{"--hook-stop", "true"},
	} {
		cmd := newRunCmd()
		require.NoError(t, cmd.ParseFlags(args))
		err := validateManagedAttachFlags(cmd)
		require.ErrorContains(t, err, "bind server configuration")
	}
	cmd := newRunCmd()
	require.NoError(t, cmd.ParseFlags([]string{"--working-dir", home, "--exec", "--session=-1", "--safety", "strict", "--yolo=false", "--dry-run"}))
	require.NoError(t, validateManagedAttachFlags(cmd))
	var output bytes.Buffer
	root := NewRootCmd()
	root.SetOut(&output)
	root.SetErr(&output)
	root.SetArgs([]string{"run", "default", "--managed-api-attach"})
	require.ErrorContains(t, root.ExecuteContext(t.Context()), "requires --managed-api")
	root = NewRootCmd()
	root.SetOut(&output)
	root.SetErr(&output)
	root.SetArgs([]string{"sessions", "list", "--managed-api-attach"})
	require.ErrorContains(t, root.ExecuteContext(t.Context()), "requires --managed-api")
	t.Setenv("ASYNC_AGENT_KIT_CONNECTION", "1")
	root = NewRootCmd()
	root.SetOut(&output)
	root.SetErr(&output)
	root.SetArgs([]string{"run", "default", "--managed-api=false", "--managed-api-attach=false", "--dry-run"})
	require.ErrorContains(t, root.ExecuteContext(t.Context()), "managed mode cannot be disabled")
	_, err := os.Stat(filepath.Join(home, ".cagent", "session.db"))
	assert.True(t, errors.Is(err, os.ErrNotExist))
}

func TestForegroundManagedAPIPrivateState(t *testing.T) {
	home := isolateSessionsList(t)
	workspace := filepath.Join(home, "workspace")
	require.NoError(t, os.Mkdir(workspace, 0o700))
	f := &apiFlags{managedAPI: true, managedAPIStateDir: filepath.Join(workspace, "state"), runConfig: config.RuntimeConfig{Config: config.Config{WorkingDir: workspace}}}
	require.ErrorContains(t, f.prepareForegroundManagedAPI(t.Context(), "default"), "outside the mounted workspace")
	assert.NoDirExists(t, filepath.Join(workspace, "state"))
	files, err := filepath.Glob(filepath.Join(workspace, "state", "*", "token"))
	require.NoError(t, err)
	assert.Empty(t, files)
}

func TestManagedAPIListenHostRequiresManagedMode(t *testing.T) {
	for _, flag := range []string{"--managed-api-listen-host", "--managed-api-listen-port"} {
		cmd := newAPICmd()
		cmd.SetArgs([]string{flag, "9182", "team.yaml"})
		err := cmd.Execute()
		require.ErrorContains(t, err, "require --managed-api")
	}
}

func TestManagedHostSessions(t *testing.T) {
	private, manifest := managedFixture(t)
	shared := filepath.Join(t.TempDir(), "sessions")
	second, err := managedStateDir(filepath.Join(t.TempDir(), "private"), manifest.Startup().Workspace)
	require.NoError(t, err)
	for _, dir := range []string{private, second} {
		require.NoError(t, managedAtomicWrite(filepath.Join(dir, "token"), []byte("test-only")))
	}
	first := &apiFlags{managedState: private, manifest: manifest, managedSessionDir: shared}
	next := &apiFlags{managedState: second, manifest: manifest, managedSessionDir: shared}
	release, err := first.prepareManagedDaemon()
	require.NoError(t, err)
	_, err = next.prepareManagedDaemon()
	require.ErrorContains(t, err, "exclusively lock")
	ctx := t.Context()
	store, err := sqlitestore.New(ctx, first.sessionDB)
	require.NoError(t, err)
	conversation := session.New()
	require.NoError(t, store.AddSession(ctx, conversation))
	require.NoError(t, store.Close())
	release()
	release, err = next.prepareManagedDaemon()
	require.NoError(t, err)
	defer release()
	store, err = sqlitestore.New(ctx, next.sessionDB)
	require.NoError(t, err)
	_, err = store.GetSession(ctx, conversation.ID)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	files, err := filepath.Glob(filepath.Join(shared, "*", "*"))
	require.NoError(t, err)
	require.Equal(t, []string{next.sessionDB}, files)
	require.NoFileExists(t, filepath.Join(private, "session.db"))
	require.NoFileExists(t, filepath.Join(second, "session.db"))
}

func TestManagedAttachReportsStartupFailure(t *testing.T) {
	workspace := isolateSessionsList(t)
	base := filepath.Join(t.TempDir(), "state")
	dir, err := managedStateDir(base, workspace)
	require.NoError(t, err)
	shared := filepath.Join(t.TempDir(), "sessions")
	require.NoError(t, os.Mkdir(shared, 0o755))
	require.NoError(t, os.Chmod(shared, 0o755))
	team := filepath.Join(workspace, "team.yaml")
	for _, tc := range []struct{ input, want string }{
		{"", "file not found"},
		{"agents: [\n  private-fixture-value: [", "line "},
		{"agents: {}\n", "at least one agent"},
		{"agents: {root: {model: openai/offline-test}}\n", "shared session directory: directory must be owned by the API user and have mode 0700"},
	} {
		if tc.input != "" {
			require.NoError(t, os.WriteFile(team, []byte(tc.input), 0o600))
		}
		cmd := newAPICmd()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{"--managed-api", "--managed-api-state-dir", base, "--managed-session-dir", shared, "--working-dir", workspace, team})
		require.Error(t, cmd.ExecuteContext(t.Context()))
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		_, err := attachManagedAPI(ctx, dir)
		cancel()
		require.ErrorContains(t, err, tc.want)
		require.NotErrorIs(t, err, context.DeadlineExceeded)
		assert.NotContains(t, err.Error(), "private-fixture-value")
	}
}
