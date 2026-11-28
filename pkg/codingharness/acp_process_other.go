//go:build !unix && !windows

package codingharness

import "os/exec"

type processTree struct{}

func configureProcessGroup(_ *exec.Cmd) {}

func attachProcessTree(_ *exec.Cmd) (*processTree, error) { return &processTree{}, nil }

func (*processTree) terminate()      {}
func (*processTree) kill()           {}
func (*processTree) finishAndClear() {}
