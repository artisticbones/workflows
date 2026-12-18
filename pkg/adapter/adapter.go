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
	workDirPlaceholder    = "{{WORKDIR}}"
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
	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		return "", fmt.Errorf("resolve work directory %s: %w", workDir, err)
	}

	args := make([]string, 0, len(tpl))
	hasPlaceholder := false
	if isCodexCommand(agentName, tpl) {
		args = codexCommandArgs(r.Config, configKey, absWorkDir, promptText, tpl)
		hasPlaceholder = true
	} else {
		for _, part := range tpl {
			if strings.Contains(part, promptPlaceholder) || strings.Contains(part, promptFilePlaceholder) || strings.Contains(part, workDirPlaceholder) {
				hasPlaceholder = true
			}
			replaced := strings.ReplaceAll(part, promptPlaceholder, promptText)
			replaced = strings.ReplaceAll(replaced, promptFilePlaceholder, absPromptFile)
			replaced = strings.ReplaceAll(replaced, workDirPlaceholder, absWorkDir)
			args = append(args, replaced)
		}
	}

	timeout := r.Config.Agents.Timeout()
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, args[0], args[1:]...)
	cmd.Dir = workDir
	cmd.WaitDelay = 500 * time.Millisecond
	if !hasPlaceholder {
		cmd.Stdin = bytes.NewReader(promptBytes)
	} else {
		cmd.Stdin = nil
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		output := joinOutput(stdout.String(), stderr.String())
		tail := tailLines(output, 30)
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return output, fmt.Errorf("agent %s timed out after %s: %w\noutput tail:\n%s", agentName, timeout, runCtx.Err(), tail)
		}
		if runCtx.Err() != nil {
			return output, fmt.Errorf("agent %s canceled: %w\noutput tail:\n%s", agentName, runCtx.Err(), tail)
		}
		return output, fmt.Errorf("agent %s failed: %w\noutput tail:\n%s", agentName, err, tail)
	}
	return joinOutput(stdout.String(), stderr.String()), nil
}

func isCodexCommand(agentName string, tpl []string) bool {
	if !strings.EqualFold(strings.TrimSpace(agentName), "codex") || len(tpl) == 0 {
		return false
	}
	name := strings.ToLower(filepath.Base(tpl[0]))
	return name == "codex" || name == "codex.exe" || name == "codex.cmd" || name == "codex.bat"
}

func codexCommandArgs(cfg *config.Config, configKey, workDir, prompt string, tpl []string) []string {
	args := []string{tpl[0], "exec"}
	if configKey == "agents.audit_commands" {
		args = append(args, "--sandbox", "read-only")
	} else if cfg.Agents.CodexDangerouslyBypassSandbox || containsArg(tpl, "--dangerously-bypass-approvals-and-sandbox") {
		args = append(args, "--dangerously-bypass-approvals-and-sandbox")
	} else {
		args = append(args, "--approve-for-me")
	}
	args = append(args, "--ephemeral", "--skip-git-repo-check", "--color", "never", "-C", workDir, prompt)
	return args
}

func containsArg(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}

func tailLines(raw string, maxLines int) string {
	if maxLines <= 0 {
		return ""
	}
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	normalized = strings.TrimRight(normalized, "\n")
	if normalized == "" {
		return "<no output>"
	}
	lines := strings.Split(normalized, "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func joinOutput(stdout, stderr string) string {
	if stdout == "" {
		return stderr
	}
	if stderr == "" {
		return stdout
	}
	return stdout + "\n" + stderr
}
