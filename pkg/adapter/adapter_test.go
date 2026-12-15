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

func TestRunner_ExecuteAndExecuteAudit(t *testing.T) {
	t.Parallel()

	echoCmd := func(arg string) []string {
		if runtime.GOOS == "windows" {
			return []string{"cmd", "/C", "echo " + arg}
		}
		return []string{"sh", "-c", "printf '%s' " + arg}
	}

	sleepCmd := func() []string {
		if runtime.GOOS == "windows" {
			return []string{"cmd", "/C", "for /L %i in (1,1,50000000) do @rem"}
		}
		return []string{"sh", "-c", "sleep 3"}
	}

	dir := t.TempDir()
	promptFile := filepath.Join(dir, "prompt.md")
	require.NoError(t, os.WriteFile(promptFile, []byte("hello-looper"), 0o644))

	cfg := config.DefaultConfig()
	cfg.Gates.TimeoutSec = 5
	cfg.Agents.Default = "mock"
	cfg.Agents.Commands["mock"] = echoCmd("run:{{PROMPT}}")
	cfg.Agents.Commands["file-agent"] = echoCmd("file:{{PROMPT_FILE}}")
	cfg.Agents.AuditCommands["mock"] = echoCmd("audit:{{PROMPT}}")
	cfg.Agents.Commands["slow"] = sleepCmd()

	tests := []struct {
		name        string
		isAudit     bool
		agent       string
		timeoutSec  int
		wantContain string
		wantErrText string
	}{
		{
			name:        "Execute expands {{PROMPT}} from agents.commands",
			isAudit:     false,
			agent:       "",
			wantContain: "run:hello-looper",
		},
		{
			name:        "Execute expands {{PROMPT_FILE}} to absolute path",
			isAudit:     false,
			agent:       "file-agent",
			wantContain: "prompt.md",
		},
		{
			name:        "ExecuteAudit uses agents.audit_commands",
			isAudit:     true,
			agent:       "",
			wantContain: "audit:hello-looper",
		},
		{
			name:        "Execute rejects missing agent with agents.commands hint",
			isAudit:     false,
			agent:       "missing",
			wantErrText: "not configured in agents.commands",
		},
		{
			name:        "ExecuteAudit rejects missing agent with agents.audit_commands hint",
			isAudit:     true,
			agent:       "file-agent",
			wantErrText: "not configured in agents.audit_commands",
		},
		{
			name:        "Execute aborts on timeout",
			isAudit:     false,
			agent:       "slow",
			timeoutSec:  1,
			wantErrText: "timed out",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			localCfg := *cfg
			if tt.timeoutSec > 0 {
				localCfg.Gates.TimeoutSec = tt.timeoutSec
			}
			runner := NewRunner(&localCfg)

			var (
				out string
				err error
			)
			if tt.isAudit {
				out, err = runner.ExecuteAudit(context.Background(), tt.agent, dir, promptFile)
			} else {
				out, err = runner.Execute(context.Background(), tt.agent, dir, promptFile)
			}

			if tt.wantErrText != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.wantErrText)
				return
			}
			require.NoError(t, err)
			require.Contains(t, out, tt.wantContain)
		})
	}
}
