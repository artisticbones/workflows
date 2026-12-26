package dag

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/artisticbones/workflows/internal/runlog"
	"github.com/artisticbones/workflows/pkg/adapter"
	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/gate"
	"github.com/artisticbones/workflows/pkg/sandbox"
	"github.com/artisticbones/workflows/pkg/state"
)

func initSingleTaskRepo(t *testing.T) (string, func(args ...string)) {
	t.Helper()

	parent := t.TempDir()
	t.Cleanup(func() {
		// Best-effort chmod so t.TempDir cleanup can remove read-only git objects on Windows.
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

func seedSingleTaskDocs(t *testing.T, repo string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".loop", "DESIGN.md"), []byte("# Design\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".loop", "TEST_PLAN.md"), []byte("# Test Plan\n"), 0o644))
}

func runSingleTaskViaScheduler(ctx context.Context, rootDir, taskName, agentName string, agentRunner AgentExecutor) error {
	cfg, err := config.Load(rootDir)
	if err != nil {
		return err
	}
	bp, err := FromTaskConfig(taskName, cfg)
	if err != nil {
		return err
	}
	if agentRunner == nil {
		agentRunner = adapter.NewRunner(cfg)
	}
	sched := NewScheduler(Options{
		RootDir:     rootDir,
		WorktreeDir: cfg.Sandbox.WorktreeDir,
		SingleTask:  true,
		Config:      cfg,
		AgentName:   agentName,
		AgentRunner: agentRunner,
	})
	_, err = sched.Run(ctx, bp)
	return err
}

func TestSingleTask_PassesOnGreenGateInWorktree(t *testing.T) {
	t.Parallel()

	repo, gitRun := initSingleTaskRepo(t)
	_, err := config.InitWithOptions(repo, config.InitOptions{Lang: "go"})
	require.NoError(t, err)
	seedSingleTaskDocs(t, repo)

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

	require.NoError(t, runSingleTaskViaScheduler(context.Background(), repo, "green-task", "", nil))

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

func TestSingleTask_ArchivesSeparatePromptsAcrossStages(t *testing.T) {
	t.Parallel()
	repo, git := initSingleTaskRepo(t)
	_, err := config.InitWithOptions(repo, config.InitOptions{Lang: "go"})
	require.NoError(t, err)
	seedSingleTaskDocs(t, repo)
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
	require.NoError(t, os.WriteFile(config.ConfigPath(repo), raw, 0o644))
	git("add", "-A")
	git("commit", "-m", "init")

	require.NoError(t, runSingleTaskViaScheduler(t.Context(), repo, "multi", "fake", nil))
	require.NoError(t, gate.CleanupTask(t.Context(), repo, "multi", true, false))
	dir, err := state.LatestArchive(repo, "multi")
	require.NoError(t, err)
	for file, stage := range map[string]string{"prompt_1.md": "first", "prompt_3.md": "second"} {
		data, err := os.ReadFile(filepath.Join(dir, file))
		require.NoError(t, err)
		require.Contains(t, string(data), "Stage "+stage)
	}
}

func TestSingleTask_MarksRolledBackOnRegression(t *testing.T) {
	t.Parallel()

	repo, gitRun := initSingleTaskRepo(t)
	_, err := config.InitWithOptions(repo, config.InitOptions{Lang: "go"})
	require.NoError(t, err)
	seedSingleTaskDocs(t, repo)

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

	err = runSingleTaskViaScheduler(context.Background(), repo, "regress-task", "claude", nil)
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

func TestSingleTask_BlocksWhenRequiredDocsMissing(t *testing.T) {
	t.Parallel()

	repo, gitRun := initSingleTaskRepo(t)
	_, err := config.InitWithOptions(repo, config.InitOptions{Lang: "go"})
	require.NoError(t, err)
	gitRun("add", "-A")
	gitRun("commit", "-m", "init without design and test plan")

	err = runSingleTaskViaScheduler(context.Background(), repo, "blocked-task", "", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), ".loop/DESIGN.md (missing)")
	require.Contains(t, err.Error(), ".loop/TEST_PLAN.md (missing)")
}

func TestSingleTask_PausesOnAgentTimeoutAndResumesWithoutBurningRound(t *testing.T) {
	t.Parallel()

	repo, gitRun := initSingleTaskRepo(t)
	_, err := config.InitWithOptions(repo, config.InitOptions{Lang: "go"})
	require.NoError(t, err)
	seedSingleTaskDocs(t, repo)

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

	err = runSingleTaskViaScheduler(context.Background(), repo, "timeout-resume-task", "slow", nil)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrAgentPaused)
	require.Contains(t, err.Error(), "paused:")
	require.Contains(t, err.Error(), "timed out")

	sb := sandbox.NewGitManager(repo)
	wtPath := sb.WorktreePath("timeout-resume-task")
	require.FileExists(t, filepath.Join(wtPath, "partial.txt"))

	ev, err := state.Load(wtPath, "timeout-resume-task")
	require.NoError(t, err)
	require.Len(t, ev.History, 1, "agent timeout must not trigger a second verify round")
	require.NotNil(t, ev.PendingResume)
	require.Equal(t, "unit", ev.PendingResume.Stage)
	require.Equal(t, 1, ev.PendingResume.Round)

	cfg.Agents.TimeoutSec = 10
	raw, err = yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.ConfigPath(repo), raw, 0o644))

	require.NoError(t, runSingleTaskViaScheduler(context.Background(), repo, "timeout-resume-task", "fast", nil))

	evAfter, err := state.Load(wtPath, "timeout-resume-task")
	require.NoError(t, err)
	require.Nil(t, evAfter.PendingResume)
	require.Len(t, evAfter.History, 2, "resume must not burn an extra verify round")
	require.Equal(t, "PASS", evAfter.History[1].Decision)
	require.NoError(t, sb.Cleanup(context.Background(), "timeout-resume-task", false, true))
}

func TestSingleTask_TripsCircuitBreakerOnThreeIdenticalErrorFingerprints(t *testing.T) {
	t.Parallel()

	repo, gitRun := initSingleTaskRepo(t)
	_, err := config.InitWithOptions(repo, config.InitOptions{Lang: "go"})
	require.NoError(t, err)
	seedSingleTaskDocs(t, repo)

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

	err = runSingleTaskViaScheduler(context.Background(), repo, "breaker-trip-task", "claude", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), gate.BreakerStatusTripped)

	sb := sandbox.NewGitManager(repo)
	wtPath := sb.WorktreePath("breaker-trip-task")
	ev, err := state.Load(wtPath, "breaker-trip-task")
	require.NoError(t, err)
	require.Equal(t, "unit", ev.CurrentPhase)
	require.NotNil(t, ev.BreakerState)
	require.True(t, ev.BreakerState.Tripped)
	require.Equal(t, gate.BreakerStatusTripped, ev.BreakerState.Status)
	require.Equal(t, 3, ev.BreakerState.ConsecutiveSameError)
	require.NoError(t, sb.Cleanup(context.Background(), "breaker-trip-task", false, true))
}

type stubSingleTaskAgent struct {
	calls      int
	lastPrompt string
}

func (s *stubSingleTaskAgent) Execute(_ context.Context, _, workDir, promptFile string) (string, error) {
	s.calls++
	if raw, err := os.ReadFile(promptFile); err == nil {
		s.lastPrompt = string(raw)
	}
	if err := os.WriteFile(filepath.Join(workDir, "fixed.txt"), []byte("ok\n"), 0o644); err != nil {
		return "", err
	}
	return "fixed", nil
}

func TestSingleTask_UsesInjectedAgentAndInjectsAgentsMD(t *testing.T) {
	t.Parallel()

	repo, gitRun := initSingleTaskRepo(t)
	_, err := config.InitWithOptions(repo, config.InitOptions{Lang: "go"})
	require.NoError(t, err)
	seedSingleTaskDocs(t, repo)
	require.NoError(t, os.WriteFile(filepath.Join(repo, config.LoopDirName, "AGENTS.md"), []byte("CUSTOM_AGENT_RULE_MARKER\n"), 0o644))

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

	agent := &stubSingleTaskAgent{}
	require.NoError(t, runSingleTaskViaScheduler(context.Background(), repo, "injected-agent", "stub", agent))
	require.Equal(t, 1, agent.calls)
	require.Contains(t, agent.lastPrompt, "CUSTOM_AGENT_RULE_MARKER")
	require.NoError(t, gate.CleanupTask(t.Context(), repo, "injected-agent", false, true))
}

type recordingPromptAgent struct {
	mu         sync.Mutex
	calls      int
	lastPrompt string
}

func (s *recordingPromptAgent) Execute(_ context.Context, _, _, promptFile string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if raw, err := os.ReadFile(promptFile); err == nil {
		s.lastPrompt = string(raw)
	}
	return "ok", nil
}

func TestBlueprint_ManualMergePolicyUsesIntegrationBranch(t *testing.T) {
	t.Parallel()

	repo, gitRun := initSingleTaskRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(repo, "README.md"), []byte("# manual\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte("MANUAL_BP_AGENT_RULE\n"), 0o644))
	gitRun("add", "-A")
	gitRun("commit", "-m", "init")

	var gateA, gateB string
	if runtime.GOOS == "windows" {
		gateA = "mkdir pkg\\a && echo a > pkg\\a\\a.txt"
		gateB = "mkdir pkg\\b && echo b > pkg\\b\\b.txt"
	} else {
		gateA = "mkdir -p pkg/a && echo a > pkg/a/a.txt"
		gateB = "mkdir -p pkg/b && echo b > pkg/b/b.txt"
	}

	bp := &Blueprint{
		Version:        "1",
		Name:           "manual-bp",
		MaxConcurrency: 2,
		MergePolicy:    MergePolicyManual,
		Nodes: []NodeSpec{
			{ID: "N1_A", WriteSet: []string{"pkg/a/"}, GateCmd: gateA, AllowEmptyTests: true},
			{ID: "N2_B", WriteSet: []string{"pkg/b/"}, GateCmd: gateB, AllowEmptyTests: true},
		},
	}

	stateDir := filepath.Join(t.TempDir(), "custom-state")
	agent := &recordingPromptAgent{}
	sched := NewScheduler(Options{
		RootDir:     repo,
		StateDir:    stateDir,
		Config:      config.DefaultConfig(),
		AgentName:   "stub",
		AgentRunner: agent,
	})
	_, err := sched.Run(context.Background(), bp)
	require.NoError(t, err)
	require.Contains(t, agent.lastPrompt, "MANUAL_BP_AGENT_RULE")

	// Main checkout must NOT have pkg/a or pkg/b yet under manual merge policy.
	require.NoFileExists(t, filepath.Join(repo, "pkg", "a", "a.txt"))
	require.NoFileExists(t, filepath.Join(repo, "pkg", "b", "b.txt"))

	// Integration branch must exist and contain both nodes after explicit merge.
	sb := sandbox.NewGitManager(repo)
	exists, err := sb.BranchExists(context.Background(), "loop/manual-bp")
	require.NoError(t, err)
	require.True(t, exists)

	st, err := LoadRunState(repo, stateDir, "manual-bp")
	require.NoError(t, err)
	require.Equal(t, BlueprintStatusPassed, st.Status)
	require.Equal(t, "loop/manual-bp", st.IntegrationBranch)
	require.Equal(t, NodeStatusPassed, st.Nodes["N1_A"].Status)
	require.Equal(t, NodeStatusPassed, st.Nodes["N2_B"].Status)

	require.NoError(t, sb.MergeBranch(context.Background(), "loop/manual-bp", "Merge blueprint manual-bp"))
	require.FileExists(t, filepath.Join(repo, "pkg", "a", "a.txt"))
	require.FileExists(t, filepath.Join(repo, "pkg", "b", "b.txt"))
	require.NoError(t, sb.DeleteBranch(context.Background(), "loop/manual-bp", false))
}

type cancelingAgent struct{}

func (cancelingAgent) Execute(context.Context, string, string, string) (string, error) {
	return "", context.Canceled
}

func TestExecuteAgentOrPause_LabelsCanceledError(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	taskName := "dag-canceled"
	promptFile := state.PromptPath(workDir, taskName, 1)
	require.NoError(t, os.MkdirAll(filepath.Dir(promptFile), 0o755))
	require.NoError(t, os.WriteFile(promptFile, []byte("# prompt\n"), 0o644))

	var logs bytes.Buffer
	logger := log.NewLogfmtLogger(&logs)
	ctx := runlog.WithLogger(context.Background(), logger)
	sched := NewScheduler(Options{
		RootDir:     workDir,
		Config:      config.DefaultConfig(),
		AgentName:   "agy",
		AgentRunner: cancelingAgent{},
		Logger:      logger,
	})
	gateRunner := gate.NewGateRunner(workDir, config.DefaultConfig(), nil)
	var out string
	err := sched.executeAgentOrPause(
		ctx,
		NodeSpec{ID: "B1_CANCEL"},
		workDir,
		taskName,
		gateRunner,
		state.ResumeState{Agent: "agy", Stage: "dag", Round: 1, PromptFile: promptFile},
		&out,
		&nodeTelemetry{execution: &state.Execution{}},
		true,
	)
	require.ErrorIs(t, err, ErrAgentPaused)
	require.ErrorIs(t, err, context.Canceled)
	require.Contains(t, err.Error(), `agent "agy" canceled at stage "dag" round 1`)
	require.Contains(t, err.Error(), "looper blueprint resume <name>")
	require.Contains(t, logs.String(), "reason=canceled")

	ev, loadErr := state.Load(workDir, taskName)
	require.NoError(t, loadErr)
	require.NotNil(t, ev.PendingResume)
	require.Equal(t, "agy", ev.PendingResume.Agent)
}

func TestResumeHint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		singleTask bool
		bpName     string
		taskName   string
		want       string
	}{
		{
			name:       "single task points to looper run",
			singleTask: true,
			bpName:     "feat-a",
			taskName:   "feat-a",
			want:       "re-run `looper run feat-a` to resume",
		},
		{
			name:       "named blueprint points to looper blueprint resume",
			singleTask: false,
			bpName:     "my-bp",
			taskName:   "dag-N1",
			want:       "run `looper blueprint resume my-bp` to resume",
		},
		{
			name:       "unnamed blueprint uses placeholder",
			singleTask: false,
			bpName:     "",
			taskName:   "dag-N1",
			want:       "run `looper blueprint resume <name>` to resume",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, resumeHint(tt.singleTask, tt.bpName, tt.taskName))
		})
	}
}

func TestScheduler_CreateDAGErrorHintsBlueprintResumeWhenPendingResumeExists(t *testing.T) {
	t.Parallel()

	repo, gitRun := initSingleTaskRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(repo, "README.md"), []byte("# lb11\n"), 0o644))
	gitRun("add", "-A")
	gitRun("commit", "-m", "init")

	sb := sandbox.NewGitManager(repo)
	wtPath, err := sb.CreateDAG(t.Context(), "dag-N1_PAUSED")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(wtPath, "partial.txt"), []byte("wip\n"), 0o644))
	require.NoError(t, state.Save(wtPath, "dag-N1_PAUSED", &state.Evidence{
		TaskName: "dag-N1_PAUSED",
		PendingResume: &state.ResumeState{
			Agent:      "agy",
			Stage:      "dag",
			Round:      1,
			PromptFile: state.PromptPath(wtPath, "dag-N1_PAUSED", 1),
			Reason:     "context canceled",
		},
	}))

	bp := &Blueprint{
		Version:     "1",
		Name:        "resume-hint-bp",
		MergePolicy: MergePolicyManual,
		Nodes: []NodeSpec{
			{ID: "N1_PAUSED", WriteSet: []string{"partial.txt"}, GateCmd: "echo ok", AllowEmptyTests: true},
		},
	}
	sched := NewScheduler(Options{
		RootDir:     repo,
		Config:      config.DefaultConfig(),
		AgentRunner: &recordingPromptAgent{},
	})
	_, err = sched.Run(t.Context(), bp)
	require.Error(t, err)
	require.ErrorContains(t, err, "preserving DAG worktree")
	require.ErrorContains(t, err, "looper blueprint resume resume-hint-bp")

	// Safety boundary preserved: dirty worktree must remain intact.
	require.FileExists(t, filepath.Join(wtPath, "partial.txt"))
	require.NoError(t, sb.Cleanup(t.Context(), "dag-N1_PAUSED", false, true))
}

func TestResolveBackupPatchLogPath(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	wtFallback := filepath.Join(root, ".loop", "worktrees", "dag-N1", ".loop", "state", "dag-N1", "changes.patch")
	runDir := filepath.Join(root, ".loop", "state", "dag-N1", "runs", "20261225T000000Z-abc")
	require.NoError(t, os.MkdirAll(runDir, 0o755))
	archivedPatch := filepath.Join(runDir, "changes.patch")
	require.NoError(t, os.WriteFile(archivedPatch, []byte("diff"), 0o644))

	tests := []struct {
		name             string
		taskName         string
		cleanupSucceeded bool
		want             string
	}{
		{
			name:             "returns archived patch path after cleanup succeeds",
			taskName:         "dag-N1",
			cleanupSucceeded: true,
			want:             archivedPatch,
		},
		{
			name:             "returns worktree fallback when cleanup failed",
			taskName:         "dag-N1",
			cleanupSucceeded: false,
			want:             wtFallback,
		},
		{
			name:             "returns fallback when no archive exists",
			taskName:         "dag-NOARCH",
			cleanupSucceeded: true,
			want:             wtFallback,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := resolveBackupPatchLogPath(root, tt.taskName, wtFallback, tt.cleanupSucceeded)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}
