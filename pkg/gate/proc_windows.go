//go:build windows

package gate

import (
	"os"
	"os/exec"
	"strconv"
)

func setupProcessGroup(_ *exec.Cmd) {}

func killProcessTree(p *os.Process) error {
	if p == nil {
		return nil
	}
	_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(p.Pid)).Run()
	return p.Kill()
}
