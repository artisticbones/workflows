//go:build !windows

package dag

import (
	"context"
	"os/exec"
)

func buildPostRunCommand(ctx context.Context, command string) *exec.Cmd {
	return exec.CommandContext(ctx, "sh", "-c", command)
}
