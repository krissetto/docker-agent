//go:build unix

package codingharness

import (
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/harness"
)

func TestACPSubprocess_ReapsDetachedDescendantOnCleanLeaderExit(t *testing.T) {
	t.Parallel()

	exe, err := os.Executable()
	require.NoError(t, err)

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")

	p, err := Factory(&latest.HarnessConfig{
		Type:    TypeACP,
		Command: exe,
		Args:    []string{"-test.run=TestACPDescendantHelperProcess", "--", pidFile},
	})
	require.NoError(t, err)

	sess, err := p.(harness.SessionOpener).Open(t.Context(), harness.OpenRequest{WorkingDir: dir})
	require.NoError(t, err)

	// Wait for the helper to write the descendant PID.
	var childPID int
	require.Eventually(t, func() bool {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || n <= 0 {
			return false
		}
		childPID = n
		return true
	}, 2*time.Second, 10*time.Millisecond)

	// Confirm the descendant is alive before Close.
	require.NoError(t, syscall.Kill(childPID, 0))

	// Close the session: the leader exits cleanly on stdin EOF, and Close must
	// still terminate the surviving descendant in the process group.
	require.NoError(t, sess.Close(t.Context()))

	require.Eventually(t, func() bool {
		err := syscall.Kill(childPID, 0)
		return err == syscall.ESRCH
	}, 2*time.Second, 20*time.Millisecond, "descendant pid %d should have been reaped", childPID)
}

func TestACPDescendantHelperProcess(t *testing.T) {
	var pidFile string
	for i, arg := range os.Args {
		if arg == "--" && i+1 < len(os.Args) {
			pidFile = os.Args[i+1]
			break
		}
	}
	if pidFile == "" {
		return
	}

	// Spawn a detached-stdio descendant in the same process group.
	child := exec.Command("sleep", "60")
	child.Stdin = nil
	child.Stdout = nil
	child.Stderr = nil
	if err := child.Start(); err != nil {
		os.Exit(2)
	}
	_ = os.WriteFile(pidFile, []byte(strconv.Itoa(child.Process.Pid)), 0o600)

	agent := &fakeACPAgent{}
	conn := acp.NewAgentSideConnection(&subprocAgent{fakeACPAgent: agent}, os.Stdout, os.Stdin)
	conn.SetLogger(slog.New(slog.DiscardHandler))
	agent.SetAgentConnection(conn)
	<-conn.Done()
	// Leader exits cleanly on EOF without killing its child.
	os.Exit(0)
}
