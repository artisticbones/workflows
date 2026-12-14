// Package adapter invokes external headless AI coding agent CLIs.
package adapter

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/artisticbones/workflows/pkg/config"
)

const (
	promptPlaceholder     = "{{PROMPT}}"
	promptFilePlaceholder = "{{PROMPT_FILE}}"
)

// Runner invokes a headless external Agent CLI with a prompt file.
type Runner struct {
	Config *config.Config
}

// NewRunner creates an adapter Runner from config.
func NewRunner(cfg *config.Config) *Runner {
	return &Runner{Config: cfg}
}

// Execute runs the configured agent CLI inside workDir with the given promptFile.
func (r *Runner) Execute(ctx context.Context, agentName, workDir, promptFile string) (string, error) {
	return r.executeWithCommands(ctx, r.Config.Agents.Commands, "agents.commands", agentName, workDir, promptFile)
}

// ExecuteAudit runs the configured read-only audit agent CLI inside workDir with the given promptFile.
func (r *Runner) ExecuteAudit(ctx context.Context, agentName, workDir, promptFile string) (string, error) {
	return r.executeWithCommands(ctx, r.Config.Agents.AuditCommands, "agents.audit_commands", agentName, workDir, promptFile)
}

func (r *Runner) executeWithCommands(ctx context.Context, commands map[string][]string, configKey, agentName, workDir, promptFile string) (string, error) {
	if agentName == "" {
		agentName = r.Config.Agents.Default
	}
	tpl, ok := commands[agentName]
	if !ok || len(tpl) == 0 {
		return "", fmt.Errorf("unsupported agent %q: not configured in %s", agentName, configKey)
	}

	promptBytes, err := os.ReadFile(promptFile)
	if err != nil {
		return "", fmt.Errorf("read prompt file %s: %w", promptFile, err)
	}
	promptText := string(promptBytes)
	absPromptFile, err := filepath.Abs(promptFile)
	if err != nil {
		return "", fmt.Errorf("resolve prompt file %s: %w", promptFile, err)
	}

	args := make([]string, 0, len(tpl))
	hasPlaceholder := false
	for _, part := range tpl {
		if strings.Contains(part, promptPlaceholder) || strings.Contains(part, promptFilePlaceholder) {
			hasPlaceholder = true
		}
		replaced := strings.ReplaceAll(part, promptPlaceholder, promptText)
		replaced = strings.ReplaceAll(replaced, promptFilePlaceholder, absPromptFile)
		args = append(args, replaced)
	}

	timeout := r.Config.Agents.Timeout()
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, args[0], args[1:]...)
	cmd.Dir = workDir
	cmd.WaitDelay = 500 * time.Millisecond
	if !hasPlaceholder {
		cmd.Stdin = bytes.NewReader(promptBytes)
	}

	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf

	if err := cmd.Run(); err != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return buf.String(), fmt.Errorf("agent %s timed out after %s: %w", agentName, timeout, runCtx.Err())
		}
		return buf.String(), fmt.Errorf("agent %s failed: %w (%s)", agentName, err, strings.TrimSpace(buf.String()))
	}
	return buf.String(), nil
}
