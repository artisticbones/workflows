//go:build !windows

// Package executil provides cross-platform subprocess tree management.
package executil

import (
	"os"
	"os/exec"
	"syscall"
	"time"
)

// ConfigureTreeKill configures cmd to run in its own process group and terminates
// the entire process tree on context cancellation or timeout.
func ConfigureTreeKill(cmd *exec.Cmd) {
	cmd.WaitDelay = 500 * time.Millisecond
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return KillProcessTree(cmd.Process)
	}
}

// KillProcessTree terminates p and all of its descendant processes.
func KillProcessTree(p *os.Process) error {
	if p == nil {
		return nil
	}
	return syscall.Kill(-p.Pid, syscall.SIGKILL)
}
