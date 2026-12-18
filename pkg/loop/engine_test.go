package loop

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/gate"
	"github.com/artisticbones/workflows/pkg/sandbox"
	"github.com/artisticbones/workflows/pkg/state"
)

func initTestGitRepo(t *testing.T) (string, func(args ...string)) {
	t.Helper()

	parent := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.Walk(parent, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			if info.IsDir() {
				_ = os.Chmod(path, 0o755)
			} else {
				_ = os.Chmod(path, 0o644)
			}
			return nil
		})
	})

	repo := filepath.Join(parent, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))

	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), "git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	gitRun("init")
	gitRun("config", "user.email", "test@example.com")
	gitRun("config", "user.name", "Test User")
	return repo, gitRun
}

func seedRequiredDocs(t *testing.T, repo string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".loop", "DESIGN.md"), []byte("# Design\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".loop", "TEST_PLAN.md"), []byte("# Test Plan\n"), 0o644))
}

func TestRun_PassesOnGreenGateInWorktree(t *testing.T) {
	t.Parallel()

	repo, gitRun := initTestGitRepo(t)
	_, err := config.InitWithOptions(repo, config.InitOptions{Lang: "go"})
	require.NoError(t, err)
	seedRequiredDocs(t, repo)

	cfg := config.DefaultConfig()
	cfg.Sandbox.WorktreeDir = "local tasks"
	cfg.Gates.LintCmd = ""
	cfg.Gates.Stages = nil
	if runtime.GOOS == "windows" {
		cfg.Gates.TestCmd = "exit /b 0"
	} else {
		cfg.Gates.TestCmd = "true"
	}
	raw, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.ConfigPath(repo), raw, 0o644))

	gitRun("add", "-A")
	gitRun("commit", "-m", "init")

	err = Run(context.Background(), Options{
		RootDir:  repo,
		TaskName: "green-task",
	})
	require.NoError(t, err)

	dir := filepath.Join(repo, "local tasks", "green-task")
	require.FileExists(t, state.ReportPath(dir, "green-task"))
	require.NoError(t, gate.CheckMergeReady(repo, "green-task"))
	require.NoError(t, gate.CleanupTask(t.Context(), repo, "green-task", true, false))
	require.NoDirExists(t, dir)
	archive, err := state.LatestArchive(repo, "green-task")
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(archive, "evidence.json"))
	rep, err := gate.GenerateTaskReport(t.Context(), repo, "green-task")
	require.NoError(t, err)
	require.Equal(t, 100, rep.CompletionRate)
	require.Equal(t, filepath.Join(archive, "REPORT.md"), rep.ReportFile)
}

func TestRunArchivesSeparatePromptsAcrossStages(t *testing.T) {
	t.Parallel()
	repo, git := initTestGitRepo(t)
	_, err := config.InitWithOptions(repo, config.InitOptions{Lang: "go"})
	require.NoError(t, err)
	seedRequiredDocs(t, repo)
	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	forStage := func(name string) config.StageConfig {
		cmd := "test -f " + name
		if runtime.GOOS == "windows" {
			cmd = "if not exist " + name + " exit /b 1"
		}
		return config.StageConfig{Name: name, Cmd: cmd}
	}
	cfg.Gates.Stages = []config.StageConfig{forStage("first"), forStage("second")}
	cfg.Agents.Commands["fake"] = []string{"sh", "-c", "if [ -f first ]; then touch second; else touch first; fi"}
	if runtime.GOOS == "windows" {
		cfg.Agents.Commands["fake"] = []string{"cmd", "/C", "if exist first (echo done > second) else (echo done > first)"}
	}
	raw, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.ConfigPath(repo), raw, 0644))
	git("add", "-A")
	git("commit", "-m", "init")
	require.NoError(t, Run(t.Context(), Options{RootDir: repo, TaskName: "multi", AgentName: "fake"}))
	require.NoError(t, gate.CleanupTask(t.Context(), repo, "multi", true, false))
	dir, err := state.LatestArchive(repo, "multi")
	require.NoError(t, err)
	for file, stage := range map[string]string{"prompt_1.md": "first", "prompt_3.md": "second"} {
		data, err := os.ReadFile(filepath.Join(dir, file))
		require.NoError(t, err)
		require.Contains(t, string(data), "Stage "+stage)
	}
}

func TestRun_MarksRolledBackOnRegression(t *testing.T) {
	t.Parallel()

	repo, gitRun := initTestGitRepo(t)
	_, err := config.InitWithOptions(repo, config.InitOptions{Lang: "go"})
	require.NoError(t, err)
	seedRequiredDocs(t, repo)

	// Script increases failure count on round 2 when marker.txt exists, triggering regression rollback.
	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.Stages = nil
	cfg.CircuitBreaker.MaxRounds = 3
	cfg.CircuitBreaker.StopOnSameError = false
	cfg.CircuitBreaker.RollbackOnRegression = true
	if runtime.GOOS == "windows" {
		cfg.Gates.TestCmd = "if exist marker.txt (echo FAILED & echo FAILED & exit /b 1) else (echo FAILED & exit /b 1)"
		cfg.Agents.Commands["claude"] = []string{"cmd", "/C", "echo regressed > marker.txt"}
	} else {
		cfg.Gates.TestCmd = "if [ -f marker.txt ]; then echo FAILED; echo FAILED; exit 1; else echo FAILED; exit 1; fi"
		cfg.Agents.Commands["claude"] = []string{"sh", "-c", "echo regressed > marker.txt"}
	}
	raw, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.ConfigPath(repo), raw, 0o644))

	gitRun("add", "-A")
	gitRun("commit", "-m", "init")

	err = Run(context.Background(), Options{
		RootDir:   repo,
		TaskName:  "regress-task",
		AgentName: "claude",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "STOP_CIRCUIT_BREAKER")

	sb := sandbox.NewGitManager(repo)
	wtPath := sb.WorktreePath("regress-task")
	ev, err := state.Load(wtPath, "regress-task")
	require.NoError(t, err)
	require.Len(t, ev.History, 2)
	require.Equal(t, 1, ev.History[0].FailureCount)
	require.Equal(t, 2, ev.History[1].FailureCount)
	require.True(t, ev.History[1].RolledBack)
	require.FileExists(t, state.ReportPath(wtPath, "regress-task"))
	require.NoError(t, sb.Cleanup(context.Background(), "regress-task", false, true))
}

func TestRun_BlocksWhenRequiredDocsMissing(t *testing.T) {
	t.Parallel()

	repo, gitRun := initTestGitRepo(t)
	_, err := config.InitWithOptions(repo, config.InitOptions{Lang: "go"})
	require.NoError(t, err)
	gitRun("add", "-A")
	gitRun("commit", "-m", "init without design and test plan")

	err = Run(context.Background(), Options{
		RootDir:  repo,
		TaskName: "blocked-task",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), ".loop/DESIGN.md (missing)")
	require.Contains(t, err.Error(), ".loop/TEST_PLAN.md (missing)")
}

func TestRun_PausesOnAgentTimeoutAndResumesWithoutBurningRound(t *testing.T) {
	t.Parallel()

	repo, gitRun := initTestGitRepo(t)
	_, err := config.InitWithOptions(repo, config.InitOptions{Lang: "go"})
	require.NoError(t, err)
	seedRequiredDocs(t, repo)

	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.Stages = nil
	cfg.Gates.TimeoutSec = 30
	cfg.Agents.TimeoutSec = 1
	cfg.CircuitBreaker.MaxRounds = 3
	if runtime.GOOS == "windows" {
		cfg.Gates.TestCmd = "if exist fixed.txt (exit /b 0) else (echo FAILED & exit /b 1)"
		cfg.Agents.Commands["slow"] = []string{"cmd", "/C", "echo partial > partial.txt & for /L %i in (1,1,50000000) do @rem"}
		cfg.Agents.Commands["fast"] = []string{"cmd", "/C", "echo done > fixed.txt"}
	} else {
		cfg.Gates.TestCmd = "if [ -f fixed.txt ]; then exit 0; else echo FAILED; exit 1; fi"
		cfg.Agents.Commands["slow"] = []string{"sh", "-c", "echo partial > partial.txt && sleep 5"}
		cfg.Agents.Commands["fast"] = []string{"sh", "-c", "echo done > fixed.txt"}
	}
	raw, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.ConfigPath(repo), raw, 0o644))

	gitRun("add", "-A")
	gitRun("commit", "-m", "init")

	// First run: round 1 verify fails, slow agent times out -> must pause immediately, preserve partial.txt, and NOT run round 2 verify.
	err = Run(context.Background(), Options{
		RootDir:   repo,
		TaskName:  "timeout-resume-task",
		AgentName: "slow",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "paused:")
	require.Contains(t, err.Error(), "timed out")
	require.Contains(t, err.Error(), filepath.Join("worktrees", "timeout-resume-task"))

	sb := sandbox.NewGitManager(repo)
	wtPath := sb.WorktreePath("timeout-resume-task")
	require.FileExists(t, filepath.Join(wtPath, "partial.txt"))

	ev, err := state.Load(wtPath, "timeout-resume-task")
	require.NoError(t, err)
	require.Len(t, ev.History, 1, "agent timeout must not trigger a second verify round")
	require.NotNil(t, ev.PendingResume)
	require.Equal(t, "unit", ev.PendingResume.Stage)
	require.Equal(t, 1, ev.PendingResume.Round)

	// Resume with fast agent: skips verify on entry, finishes fix, clears PendingResume, then verifies PASS on round 2.
	cfg.Agents.TimeoutSec = 10
	raw, err = yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.ConfigPath(repo), raw, 0o644))

	err = Run(context.Background(), Options{
		RootDir:   repo,
		TaskName:  "timeout-resume-task",
		AgentName: "fast",
	})
	require.NoError(t, err)

	evAfter, err := state.Load(wtPath, "timeout-resume-task")
	require.NoError(t, err)
	require.Nil(t, evAfter.PendingResume)
	require.Len(t, evAfter.History, 2, "resume must not burn an extra verify round")
	require.Equal(t, "PASS", evAfter.History[1].Decision)
	require.NoError(t, sb.Cleanup(context.Background(), "timeout-resume-task", false, true))
}

func TestRun_TripsCircuitBreakerOnThreeIdenticalErrorFingerprints(t *testing.T) {
	t.Parallel()

	repo, gitRun := initTestGitRepo(t)
	_, err := config.InitWithOptions(repo, config.InitOptions{Lang: "go"})
	require.NoError(t, err)
	seedRequiredDocs(t, repo)

	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.Stages = nil
	cfg.CircuitBreaker.MaxRounds = 5
	cfg.CircuitBreaker.StopOnSameError = false
	cfg.CircuitBreaker.RollbackOnRegression = false
	if runtime.GOOS == "windows" {
		cfg.Gates.TestCmd = "if exist r2.txt (echo 2026-12-17T10:00:03Z FAIL TestLoopBreaker (0.03s) 0xc00003 & exit /b 1) else if exist r1.txt (echo 2026-12-17T10:00:02Z FAIL TestLoopBreaker (0.02s) 0xc00002 & exit /b 1) else (echo 2026-12-17T10:00:01Z FAIL TestLoopBreaker (0.01s) 0xc00001 & exit /b 1)"
		cfg.Agents.Commands["claude"] = []string{"cmd", "/C", "if exist r1.txt (echo 2 > r2.txt) else (echo 1 > r1.txt)"}
	} else {
		cfg.Gates.TestCmd = "if [ -f r2.txt ]; then echo '2026-12-17T10:00:03Z FAIL TestLoopBreaker (0.03s) 0xc00003'; elif [ -f r1.txt ]; then echo '2026-12-17T10:00:02Z FAIL TestLoopBreaker (0.02s) 0xc00002'; else echo '2026-12-17T10:00:01Z FAIL TestLoopBreaker (0.01s) 0xc00001'; fi; exit 1"
		cfg.Agents.Commands["claude"] = []string{"sh", "-c", "if [ -f r1.txt ]; then echo 2 > r2.txt; else echo 1 > r1.txt; fi"}
	}
	raw, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.ConfigPath(repo), raw, 0o644))

	gitRun("add", "-A")
	gitRun("commit", "-m", "init")

	err = Run(context.Background(), Options{
		RootDir:   repo,
		TaskName:  "breaker-trip-task",
		AgentName: "claude",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), BreakerStatusTripped)

	sb := sandbox.NewGitManager(repo)
	wtPath := sb.WorktreePath("breaker-trip-task")
	ev, err := state.Load(wtPath, "breaker-trip-task")
	require.NoError(t, err)
	require.Equal(t, "unit", ev.CurrentPhase)
	require.NotNil(t, ev.BreakerState)
	require.True(t, ev.BreakerState.Tripped)
	require.Equal(t, BreakerStatusTripped, ev.BreakerState.Status)
	require.Equal(t, 3, ev.BreakerState.ConsecutiveSameError)
	require.NoError(t, sb.Cleanup(context.Background(), "breaker-trip-task", false, true))
}

type stubLoopAgent struct {
	calls int
}

func (s *stubLoopAgent) Execute(_ context.Context, _, workDir, _ string) (string, error) {
	s.calls++
	if err := os.WriteFile(filepath.Join(workDir, "fixed.txt"), []byte("ok\n"), 0o644); err != nil {
		return "", err
	}
	return "fixed", nil
}

func TestRun_UsesInjectedAgentExecutor(t *testing.T) {
	t.Parallel()

	repo, gitRun := initTestGitRepo(t)
	_, err := config.InitWithOptions(repo, config.InitOptions{Lang: "go"})
	require.NoError(t, err)
	seedRequiredDocs(t, repo)

	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.Stages = nil
	if runtime.GOOS == "windows" {
		cfg.Gates.TestCmd = "if exist fixed.txt (exit /b 0) else (echo FAILED & exit /b 1)"
	} else {
		cfg.Gates.TestCmd = "if [ -f fixed.txt ]; then exit 0; else echo FAILED; exit 1; fi"
	}
	raw, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.ConfigPath(repo), raw, 0o644))
	gitRun("add", "-A")
	gitRun("commit", "-m", "init")

	agent := &stubLoopAgent{}
	err = Run(context.Background(), Options{
		RootDir:     repo,
		TaskName:    "injected-agent",
		AgentName:   "stub",
		AgentRunner: agent,
	})
	require.NoError(t, err)
	require.Equal(t, 1, agent.calls)
	require.NoError(t, gate.CleanupTask(t.Context(), repo, "injected-agent", false, true))
}
