package adapter

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/artisticbones/workflows/pkg/config"
)

// TestHelperProcess is invoked as a fast, cross-platform subprocess by adapter tests
// to avoid Windows PowerShell cold-start timeouts on CI runners.
func TestHelperProcess(t *testing.T) {
	args := flag.Args()
	if len(args) == 0 {
		return
	}
	switch args[0] {
	case "looper-echo-stdin":
		if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	case "looper-echo-arg":
		if len(args) > 1 {
			_, _ = fmt.Fprint(os.Stdout, args[1])
		}
		os.Exit(0)
	case "looper-codex-args":
		_, _ = fmt.Fprint(os.Stdout, strings.Join(args[1:], "\n"))
		os.Exit(0)
	case "looper-fail-output":
		for i := 1; i <= 40; i++ {
			_, _ = fmt.Fprintf(os.Stderr, "diagnostic-%02d\n", i)
		}
		os.Exit(7)
	case "looper-timeout-output":
		for i := 1; i <= 40; i++ {
			_, _ = fmt.Fprintf(os.Stderr, "timeout-diagnostic-%02d\n", i)
		}
		time.Sleep(5 * time.Second)
		os.Exit(0)
	case "looper-sleep":
		time.Sleep(5 * time.Second)
		os.Exit(0)
	}
}

func TestRunner_StdinAndPlaceholderPromptDelivery(t *testing.T) {
	t.Parallel()

	exe, err := os.Executable()
	require.NoError(t, err)

	readStdinCmd := []string{exe, "-test.run=^TestHelperProcess$", "--", "looper-echo-stdin"}
	echoPromptCmd := []string{exe, "-test.run=^TestHelperProcess$", "--", "looper-echo-arg", "{{PROMPT}}"}
	echoPromptFileCmd := []string{exe, "-test.run=^TestHelperProcess$", "--", "looper-echo-arg", "{{PROMPT_FILE}}"}

	dir := t.TempDir()
	// 40KB prompt exceeds Windows CreateProcess 32KB argv limit and must succeed over stdin.
	largePrompt := "BEGIN-MARKER-" + strings.Repeat("x", 40*1024) + "-END-MARKER"
	largePromptFile := filepath.Join(dir, "large_prompt.md")
	require.NoError(t, os.WriteFile(largePromptFile, []byte(largePrompt), 0o644))

	smallPromptFile := filepath.Join(dir, "small_prompt.md")
	require.NoError(t, os.WriteFile(smallPromptFile, []byte("hello-inline"), 0o644))

	cfg := config.DefaultConfig()
	cfg.Gates.TimeoutSec = 1
	cfg.Agents.TimeoutSec = 10
	cfg.Agents.Commands["stdin-agent"] = readStdinCmd
	cfg.Agents.Commands["inline-agent"] = echoPromptCmd
	cfg.Agents.Commands["file-agent"] = echoPromptFileCmd
	cfg.Agents.AuditCommands["stdin-audit"] = readStdinCmd

	runner := NewRunner(cfg)

	tests := []struct {
		name         string
		isAudit      bool
		agent        string
		promptFile   string
		wantContains []string
	}{
		{
			name:         "ExecuteAudit delivers 40KB prompt over stdin",
			isAudit:      true,
			agent:        "stdin-audit",
			promptFile:   largePromptFile,
			wantContains: []string{"BEGIN-MARKER-", "-END-MARKER"},
		},
		{
			name:         "Execute delivers 40KB prompt over stdin",
			isAudit:      false,
			agent:        "stdin-agent",
			promptFile:   largePromptFile,
			wantContains: []string{"BEGIN-MARKER-", "-END-MARKER"},
		},
		{
			name:         "Execute expands inline {{PROMPT}} placeholder",
			isAudit:      false,
			agent:        "inline-agent",
			promptFile:   smallPromptFile,
			wantContains: []string{"hello-inline"},
		},
		{
			name:         "Execute expands {{PROMPT_FILE}} placeholder",
			isAudit:      false,
			agent:        "file-agent",
			promptFile:   smallPromptFile,
			wantContains: []string{"small_prompt.md"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var (
				out string
				err error
			)
			if tt.isAudit {
				out, err = runner.ExecuteAudit(context.Background(), tt.agent, dir, tt.promptFile)
			} else {
				out, err = runner.Execute(context.Background(), tt.agent, dir, tt.promptFile)
			}
			require.NoError(t, err)
			for _, want := range tt.wantContains {
				require.Contains(t, out, want)
			}
		})
	}
}

func TestRunner_UsesAgentsTimeoutIndependentOfGatesTimeout(t *testing.T) {
	t.Parallel()

	exe, err := os.Executable()
	require.NoError(t, err)
	sleepCmd := []string{exe, "-test.run=^TestHelperProcess$", "--", "looper-sleep"}

	dir := t.TempDir()
	promptFile := filepath.Join(dir, "prompt.md")
	require.NoError(t, os.WriteFile(promptFile, []byte("prompt"), 0o644))

	cfg := config.DefaultConfig()
	cfg.Gates.TimeoutSec = 60
	cfg.Agents.TimeoutSec = 1
	cfg.Agents.Commands["slow"] = sleepCmd

	_, err = NewRunner(cfg).Execute(context.Background(), "slow", dir, promptFile)
	require.Error(t, err)
	require.Contains(t, err.Error(), "timed out after 1s")
}

func TestRunner_CodexUsesPositionalPromptAndWorkdir(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := config.DefaultConfig()
	args := codexCommandArgs(cfg, "agents.commands", dir, "codex prompt", []string{"codex"})
	require.Equal(t, []string{"codex", "exec", "--approve-for-me", "--ephemeral", "--skip-git-repo-check", "--color", "never", "-C", dir, "codex prompt"}, args)
}

func TestRunner_CodexCanUseDangerousBypassFlag(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.Agents.CodexDangerouslyBypassSandbox = true
	args := codexCommandArgs(cfg, "agents.commands", dir, "prompt", []string{"codex"})
	require.Contains(t, args, "--dangerously-bypass-approvals-and-sandbox")
	require.NotContains(t, args, "--approve-for-me")
}

func TestRunner_AttachesOutputTailToNonZeroExit(t *testing.T) {
	t.Parallel()

	exe, err := os.Executable()
	require.NoError(t, err)
	dir := t.TempDir()
	promptFile := filepath.Join(dir, "prompt.md")
	require.NoError(t, os.WriteFile(promptFile, []byte("prompt"), 0o644))
	cfg := config.DefaultConfig()
	cfg.Agents.Commands["failing"] = []string{exe, "-test.run=^TestHelperProcess$", "--", "looper-fail-output"}

	_, err = NewRunner(cfg).Execute(context.Background(), "failing", dir, promptFile)
	require.Error(t, err)
	require.Contains(t, err.Error(), "output tail:")
	require.Contains(t, err.Error(), "diagnostic-40")
	require.NotContains(t, err.Error(), "diagnostic-01")
}

func TestRunner_AttachesOutputTailToTimeout(t *testing.T) {
	t.Parallel()

	exe, err := os.Executable()
	require.NoError(t, err)
	dir := t.TempDir()
	promptFile := filepath.Join(dir, "prompt.md")
	require.NoError(t, os.WriteFile(promptFile, []byte("prompt"), 0o644))
	cfg := config.DefaultConfig()
	cfg.Agents.TimeoutSec = 1
	cfg.Agents.Commands["timeout-output"] = []string{exe, "-test.run=^TestHelperProcess$", "--", "looper-timeout-output"}

	_, err = NewRunner(cfg).Execute(context.Background(), "timeout-output", dir, promptFile)
	require.Error(t, err)
	require.Contains(t, err.Error(), "timed out after 1s")
	require.Contains(t, err.Error(), "output tail:")
	require.Contains(t, err.Error(), "timeout-diagnostic-40")
	require.NotContains(t, err.Error(), "timeout-diagnostic-01")
}
