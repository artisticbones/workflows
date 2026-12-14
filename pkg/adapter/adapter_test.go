package adapter

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/artisticbones/workflows/pkg/config"
)

func TestRunner_StdinAndPlaceholderPromptDelivery(t *testing.T) {
	t.Parallel()

	readStdinCmd := []string{"cat"}
	echoPromptCmd := []string{"sh", "-c", "printf '%s' {{PROMPT}}"}
	echoPromptFileCmd := []string{"sh", "-c", "printf '%s' {{PROMPT_FILE}}"}
	if runtime.GOOS == "windows" {
		readStdinCmd = []string{"powershell", "-NoProfile", "-Command", "$input | Out-String"}
		echoPromptCmd = []string{"cmd", "/C", "echo {{PROMPT}}"}
		echoPromptFileCmd = []string{"cmd", "/C", "echo {{PROMPT_FILE}}"}
	}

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

	sleepCmd := []string{"sh", "-c", "sleep 3"}
	if runtime.GOOS == "windows" {
		sleepCmd = []string{"cmd", "/C", "for /L %i in (1,1,50000000) do @rem"}
	}

	dir := t.TempDir()
	promptFile := filepath.Join(dir, "prompt.md")
	require.NoError(t, os.WriteFile(promptFile, []byte("prompt"), 0o644))

	cfg := config.DefaultConfig()
	cfg.Gates.TimeoutSec = 60
	cfg.Agents.TimeoutSec = 1
	cfg.Agents.Commands["slow"] = sleepCmd

	_, err := NewRunner(cfg).Execute(context.Background(), "slow", dir, promptFile)
	require.Error(t, err)
	require.Contains(t, err.Error(), "timed out after 1s")
}
