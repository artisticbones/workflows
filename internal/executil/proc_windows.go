//go:build windows

// Package executil provides cross-platform subprocess tree management.
package executil

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// ConfigureTreeKill configures cmd to terminate its entire process tree
// on context cancellation or timeout.
func ConfigureTreeKill(cmd *exec.Cmd) {
	cmd.WaitDelay = 500 * time.Millisecond
	cmd.Cancel = func() error {
		return KillProcessTree(cmd.Process)
	}
}

// KillProcessTree terminates p and all of its descendant processes.
func KillProcessTree(p *os.Process) error {
	if p == nil {
		return nil
	}
	// Best-effort process tree termination before falling back to p.Kill() below.
	_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(p.Pid)).Run()
	if err := p.Kill(); err != nil && !isProcessExitError(err) {
		return err
	}
	return nil
}

func isProcessExitError(err error) bool {
	if errors.Is(err, os.ErrProcessDone) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "invalid argument")
}
