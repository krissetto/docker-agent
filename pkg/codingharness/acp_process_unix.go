//go:build unix

package codingharness

import (
	"os/exec"
	"sync"
	"syscall"
)

type processTree struct {
	mu   sync.Mutex
	pgid int
}

func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func attachProcessTree(cmd *exec.Cmd) (*processTree, error) {
	if cmd == nil || cmd.Process == nil {
		return &processTree{}, nil
	}
	return &processTree{pgid: cmd.Process.Pid}, nil
}

func (p *processTree) terminate() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pgid <= 0 {
		return
	}
	_ = syscall.Kill(-p.pgid, syscall.SIGTERM)
}

func (p *processTree) kill() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pgid <= 0 {
		return
	}
	_ = syscall.Kill(-p.pgid, syscall.SIGKILL)
}

// finishAndClear runs in the Wait goroutine immediately after cmd.Wait returns
// and before waitDone is closed. It reaps any remaining descendants in the
// process group and clears pgid so later Close calls never signal a reused PGID.
func (p *processTree) finishAndClear() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pgid <= 0 {
		return
	}
	_ = syscall.Kill(-p.pgid, syscall.SIGKILL)
	p.pgid = 0
}
