//go:build windows

package gate

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

func setupProcessGroup(_ *exec.Cmd) {}

func killProcessTree(p *os.Process) error {
	if p == nil {
		return nil
	}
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
