package codingharness

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os/exec"
	"sync"
	"time"
)

// subprocessTransport runs an ACP agent as a child subprocess in its own
// process group / job object with bounded stderr capture and clean teardown.
type subprocessTransport struct {
	tree   *processTree
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr *boundedStderr

	waitDone  chan struct{}
	closeOnce sync.Once
}

func startACPSubprocess(_ context.Context, spec acpCommandSpec, workingDir string) (acpTransport, error) {
	cmd := exec.Command(spec.Command, spec.Args...)
	cmd.Dir = workingDir
	cmd.WaitDelay = acpCloseEOFGrace
	configureProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("acp stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("acp stdout pipe: %w", err)
	}

	stderr := newBoundedStderr(defaultMaxStderrBytes)
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			if spec.Name != "acp/custom" {
				return nil, fmt.Errorf("%s: install %s on the execution host or configure a custom harness.command: %w", spec.Name, spec.Command, fs.ErrNotExist)
			}
			return nil, fmt.Errorf("ACP executable not found; install the adapter or check harness.command on the execution host: %w", fs.ErrNotExist)
		}
		return nil, errors.New("ACP subprocess could not start; check executable permissions and the session working directory")
	}

	tree, err := attachProcessTree(cmd)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("attach acp subprocess tree: %w", err)
	}

	t := &subprocessTransport{
		tree:     tree,
		stdin:    stdin,
		stdout:   stdout,
		stderr:   stderr,
		waitDone: make(chan struct{}),
	}

	go func() {
		_ = cmd.Wait()
		t.tree.finishAndClear()
		close(t.waitDone)
	}()

	return t, nil
}

func (t *subprocessTransport) PeerInput() io.Writer  { return t.stdin }
func (t *subprocessTransport) PeerOutput() io.Reader { return t.stdout }
func (t *subprocessTransport) Done() <-chan struct{} { return t.waitDone }
func (t *subprocessTransport) StderrDiagnostic() string {
	return t.stderr.Diagnostic()
}

func (t *subprocessTransport) Close(ctx context.Context) error {
	t.closeOnce.Do(func() {
		// 1. Signal EOF on stdin so well-behaved agents exit cleanly.
		_ = t.stdin.Close()

		waitGrace := func(d time.Duration) bool {
			timer := time.NewTimer(d)
			defer timer.Stop()
			select {
			case <-t.waitDone:
				return true
			case <-timer.C:
				return false
			case <-ctx.Done():
				return false
			}
		}

		// 2. Escalate to SIGTERM then SIGKILL on the whole process tree if still running.
		if !waitGrace(acpCloseEOFGrace) {
			t.tree.terminate()
			if !waitGrace(acpCloseTermGrace) {
				t.tree.kill()
				<-t.waitDone
			}
		}

		_ = t.stdout.Close()
	})
	return nil
}

// gatedReader blocks Read until ready is closed, guaranteeing SetLogger runs
// before acp.ClientSideConnection consumes any bytes from peer output.
type gatedReader struct {
	r     io.Reader
	ready chan struct{}
}

func (g *gatedReader) Read(p []byte) (int, error) {
	<-g.ready
	return g.r.Read(p)
}
