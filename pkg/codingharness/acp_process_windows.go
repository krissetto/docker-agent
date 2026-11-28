//go:build windows

package codingharness

import (
	"fmt"
	"os/exec"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

type processTree struct {
	mu            sync.Mutex
	cmd           *exec.Cmd
	jobHandle     windows.Handle
	processHandle windows.Handle
}

func configureProcessGroup(_ *exec.Cmd) {}

func attachProcessTree(cmd *exec.Cmd) (*processTree, error) {
	if cmd == nil || cmd.Process == nil {
		return &processTree{}, nil
	}

	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create windows job object: %w", err)
	}

	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), //nolint:gosec // Windows API requires unsafe.Pointer
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("configure windows job object: %w", err)
	}

	handle, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid)) //nolint:gosec // proc.Pid fits in uint32 on Windows
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("open windows process handle: %w", err)
	}

	if err := windows.AssignProcessToJobObject(job, handle); err != nil {
		_ = windows.CloseHandle(handle)
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("assign process to windows job object: %w", err)
	}

	return &processTree{
		cmd:           cmd,
		jobHandle:     job,
		processHandle: handle,
	}, nil
}

func (p *processTree) terminate() {
	p.kill()
}

func (p *processTree) kill() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closeHandlesLocked()
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
}

func (p *processTree) finishAndClear() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closeHandlesLocked()
	p.cmd = nil
}

func (p *processTree) closeHandlesLocked() {
	if p.processHandle != 0 {
		_ = windows.CloseHandle(p.processHandle)
		p.processHandle = 0
	}
	if p.jobHandle != 0 {
		_ = windows.CloseHandle(p.jobHandle)
		p.jobHandle = 0
	}
}
