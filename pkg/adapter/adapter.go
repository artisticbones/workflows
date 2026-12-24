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
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/artisticbones/workflows/internal/executil"
	"github.com/artisticbones/workflows/internal/runlog"
	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/state"
)

const (
	promptPlaceholder     = "{{PROMPT}}"
	promptFilePlaceholder = "{{PROMPT_FILE}}"
	workDirPlaceholder    = "{{WORKDIR}}"
	// windowsInlinePromptLimit keeps Codex argv safely below Windows' 32KB CreateProcess limit.
	windowsInlinePromptLimit = 24 * 1024
)

// Runner invokes a headless external Agent CLI with a prompt file.
type Runner struct {
	Config *config.Config
}

// NewRunner creates an adapter Runner from config.
func NewRunner(cfg *config.Config) *Runner {
	return &Runner{Config: cfg}
}

// ExecMeta captures telemetry emitted by one external Agent CLI invocation.
type ExecMeta struct {
	Agent       string
	Model       string
	Duration    time.Duration
	ExitCode    *int
	PromptBytes int64
	StdoutBytes int64
	StderrBytes int64
}

// Execute runs the configured agent CLI inside workDir with the given promptFile.
func (r *Runner) Execute(ctx context.Context, agentName, workDir, promptFile string) (string, error) {
	out, _, err := r.ExecuteWithMeta(ctx, agentName, workDir, promptFile)
	return out, err
}

// ExecuteWithMeta runs the configured agent CLI and returns output alongside invocation telemetry.
func (r *Runner) ExecuteWithMeta(ctx context.Context, agentName, workDir, promptFile string) (string, ExecMeta, error) {
	if r == nil || r.Config == nil {
		return "", ExecMeta{}, fmt.Errorf("adapter runner config is required")
	}
	return r.executeWithCommands(ctx, r.Config.Agents.Commands, "agents.commands", agentName, workDir, promptFile)
}

// ExecuteAudit runs the configured read-only audit agent CLI inside workDir with the given promptFile.
func (r *Runner) ExecuteAudit(ctx context.Context, agentName, workDir, promptFile string) (string, error) {
	if r == nil || r.Config == nil {
		return "", fmt.Errorf("adapter runner config is required")
	}
	out, _, err := r.executeWithCommands(ctx, r.Config.Agents.AuditCommands, "agents.audit_commands", agentName, workDir, promptFile)
	return out, err
}

func (r *Runner) executeWithCommands(ctx context.Context, commands map[string][]string, configKey, agentName, workDir, promptFile string) (string, ExecMeta, error) {
	if agentName == "" {
		agentName = r.Config.Agents.Default
	}
	resolved, tpl, ok := config.ResolveAgentCommand(commands, agentName)
	if !ok {
		return "", ExecMeta{Agent: agentName}, fmt.Errorf("unsupported agent %q: not configured in %s", agentName, configKey)
	}
	agentName = resolved
	meta := ExecMeta{
		Agent: agentName,
		Model: extractModelFlag(tpl),
	}

	promptBytes, err := os.ReadFile(promptFile)
	if err != nil {
		return "", meta, fmt.Errorf("read prompt file %s: %w", promptFile, err)
	}
	meta.PromptBytes = int64(len(promptBytes))
	promptText := string(promptBytes)
	absPromptFile, err := filepath.Abs(promptFile)
	if err != nil {
		return "", meta, fmt.Errorf("resolve prompt file %s: %w", promptFile, err)
	}
	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		return "", meta, fmt.Errorf("resolve work directory %s: %w", workDir, err)
	}

	isCodex := isCodexCommand(agentName, tpl)
	if isCodex {
		tpl = codexTemplate(r.Config, configKey == "agents.audit_commands", tpl)
	}
	useCodexStdin := isCodex && runtime.GOOS == "windows" && len(promptText) > windowsInlinePromptLimit
	args := make([]string, len(tpl))
	hasPrompt := false
	expand := strings.NewReplacer(promptPlaceholder, promptText, promptFilePlaceholder, absPromptFile, workDirPlaceholder, absWorkDir)
	for i, part := range tpl {
		if useCodexStdin && part == promptPlaceholder {
			args[i] = "-"
			continue
		}
		if strings.Contains(part, promptPlaceholder) || strings.Contains(part, promptFilePlaceholder) {
			hasPrompt = true
		}
		args[i] = expand.Replace(part)
	}

	timeout := r.Config.Agents.Timeout()
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, args[0], args[1:]...)
	cmd.Dir = workDir
	executil.ConfigureTreeKill(cmd)
	if !hasPrompt || useCodexStdin {
		cmd.Stdin = bytes.NewReader(promptBytes)
	} else {
		cmd.Stdin = nil
	}

	var stdout, stderr bytes.Buffer
	activity := runlog.ActivityFrom(ctx)
	if activity != nil {
		cmd.Stdout = &countingWriter{buf: &stdout, record: activity.AddStdout}
		cmd.Stderr = &countingWriter{buf: &stderr, record: activity.AddStderr}
	} else {
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
	}

	start := time.Now()
	err = cmd.Run()
	meta.Duration = time.Since(start)
	meta.StdoutBytes = int64(stdout.Len())
	meta.StderrBytes = int64(stderr.Len())
	if cmd.ProcessState != nil {
		code := cmd.ProcessState.ExitCode()
		meta.ExitCode = &code
	}
	if err != nil {
		output := joinOutput(stdout.String(), stderr.String())
		tail := tailLines(output, 30)
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return output, meta, fmt.Errorf("agent %s timed out after %s: %w\noutput tail:\n%s", agentName, timeout, runCtx.Err(), tail)
		}
		if runCtx.Err() != nil {
			return output, meta, fmt.Errorf("agent %s canceled: %w\noutput tail:\n%s", agentName, runCtx.Err(), tail)
		}
		return output, meta, fmt.Errorf("agent %s failed: %w\noutput tail:\n%s", agentName, err, tail)
	}
	if configKey == "agents.audit_commands" {
		return stdout.String(), meta, nil
	}
	return joinOutput(stdout.String(), stderr.String()), meta, nil
}

func extractModelFlag(tpl []string) string {
	for i := 0; i < len(tpl); i++ {
		arg := tpl[i]
		if arg == "--model" || arg == "-m" {
			if i+1 < len(tpl) {
				return strings.TrimSpace(tpl[i+1])
			}
			continue
		}
		if val, ok := strings.CutPrefix(arg, "--model="); ok {
			return strings.TrimSpace(val)
		}
	}
	return ""
}

func isCodexCommand(agentName string, tpl []string) bool {
	if !strings.EqualFold(strings.TrimSpace(agentName), "codex") || len(tpl) == 0 {
		return false
	}
	name := strings.ToLower(filepath.Base(tpl[0]))
	return name == "codex" || name == "codex.exe" || name == "codex.cmd" || name == "codex.bat"
}

// codexTemplate preserves user options while replacing legacy invocation and sandbox flags.
func codexTemplate(cfg *config.Config, audit bool, tpl []string) []string {
	bypass := cfg.Agents.CodexDangerouslyBypassSandbox || slices.Contains(tpl, "--dangerously-bypass-approvals-and-sandbox")
	var extra []string
	for i := 1; i < len(tpl); i++ {
		arg := tpl[i]
		key, _, inline := strings.Cut(arg, "=")
		switch key {
		case "exec", "--full-auto", "--approve-for-me", "--dangerously-bypass-approvals-and-sandbox", "--yolo",
			"--ephemeral", "--skip-git-repo-check", "-", promptPlaceholder, promptFilePlaceholder:
			continue
		case "-C", "--cd", "--color":
			if !inline {
				i++
			}
		case "-s", "--sandbox":
			if audit || bypass {
				if !inline {
					i++
				}
				continue
			}
			extra = append(extra, arg)
		default:
			extra = append(extra, arg)
		}
	}
	args := config.CodexCommand(audit, bypass, extra...)
	args[0] = tpl[0]
	return args
}

func tailLines(raw string, maxLines int) string {
	if maxLines <= 0 {
		return ""
	}
	tail := strings.TrimSpace(state.TailLines(raw, maxLines))
	if tail == "" {
		return "<no output>"
	}
	return tail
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

type countingWriter struct {
	buf    *bytes.Buffer
	record func(int)
}

func (w *countingWriter) Write(p []byte) (int, error) {
	n, err := w.buf.Write(p)
	if n > 0 && w.record != nil {
		w.record(n)
	}
	return n, err
}
