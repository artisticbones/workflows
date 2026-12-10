//go:build mock

package loop

import (
	"context"
	"os"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/sandbox"
	"github.com/artisticbones/workflows/pkg/state"
)

func TestRun_MockAgentFixesFailureOnRetry(t *testing.T) {
	t.Parallel()

	repo, gitRun := initTestGitRepo(t)
	_, err := config.InitWithOptions(repo, config.InitOptions{Lang: "go"})
	require.NoError(t, err)

	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.Stages = nil
	cfg.CircuitBreaker.MaxRounds = 3
	if runtime.GOOS == "windows" {
		cfg.Gates.TestCmd = "if exist fixed.txt (exit /b 0) else (echo FAILED: missing fixed.txt & exit /b 1)"
		cfg.Agents.Commands["mock"] = []string{"cmd", "/C", "echo ok > fixed.txt"}
	} else {
		cfg.Gates.TestCmd = "if [ -f fixed.txt ]; then exit 0; else echo 'FAILED: missing fixed.txt'; exit 1; fi"
		cfg.Agents.Commands["mock"] = []string{"sh", "-c", "echo ok > fixed.txt"}
	}
	raw, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.ConfigPath(repo), raw, 0o644))

	gitRun("add", "-A")
	gitRun("commit", "-m", "init")

	err = Run(context.Background(), Options{
		RootDir:   repo,
		TaskName:  "mock-fix-task",
		AgentName: "mock",
	})
	require.NoError(t, err)

	sb := sandbox.NewGitManager(repo)
	wtPath := sb.WorktreePath("mock-fix-task")
	ev, err := state.Load(wtPath, "mock-fix-task")
	require.NoError(t, err)
	require.Len(t, ev.History, 2)
	require.Equal(t, "RETRY", ev.History[0].Decision)
	require.Equal(t, "PASS", ev.History[1].Decision)
	require.FileExists(t, state.ReportPath(wtPath, "mock-fix-task"))
	require.NoError(t, sb.Cleanup(context.Background(), "mock-fix-task", false, true))
}

func TestRun_MockAgentSameFilesPatchLoopHaltsAndRollsBack(t *testing.T) {
	t.Parallel()

	repo, gitRun := initTestGitRepo(t)
	_, err := config.InitWithOptions(repo, config.InitOptions{Lang: "go"})
	require.NoError(t, err)

	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.Stages = nil
	cfg.CircuitBreaker.MaxRounds = 4
	cfg.CircuitBreaker.StopOnSameError = false
	cfg.CircuitBreaker.RollbackOnRegression = true
	if runtime.GOOS == "windows" {
		cfg.Gates.TestCmd = "echo FAILED %RANDOM% & exit /b 1"
		cfg.Agents.Commands["mock"] = []string{"cmd", "/C", "echo patch >> app.txt"}
	} else {
		cfg.Gates.TestCmd = "echo FAILED $(date +%s%N) && exit 1"
		cfg.Agents.Commands["mock"] = []string{"sh", "-c", "echo patch >> app.txt"}
	}
	raw, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.ConfigPath(repo), raw, 0o644))

	gitRun("add", "-A")
	gitRun("commit", "-m", "init")

	err = Run(context.Background(), Options{
		RootDir:   repo,
		TaskName:  "mock-same-files",
		AgentName: "mock",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "STOP_CIRCUIT_BREAKER")

	sb := sandbox.NewGitManager(repo)
	wtPath := sb.WorktreePath("mock-same-files")
	ev, err := state.Load(wtPath, "mock-same-files")
	require.NoError(t, err)
	require.True(t, ev.History[len(ev.History)-1].RolledBack)
	require.Contains(t, ev.Stage("unit").RollbackReason, "PATCH_LOOP_SAME_FILES")
	require.NoError(t, sb.Cleanup(context.Background(), "mock-same-files", false, true))
}
