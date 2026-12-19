package gate

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/state"
)

func seedRequiredDocs(t *testing.T, dir string) {
	t.Helper()
	loopDir := filepath.Join(dir, config.LoopDirName)
	require.NoError(t, os.MkdirAll(loopDir, 0o755))
	for _, name := range []string{"SPEC.md", "DESIGN.md", "TEST_PLAN.md"} {
		require.NoError(t, os.WriteFile(filepath.Join(loopDir, name), []byte("# "+name+"\ncontent\n"), 0o644))
	}
}

func okCmd() string {
	if runtime.GOOS == "windows" {
		return "exit /b 0"
	}
	return "true"
}

func failCmd(msg string) string {
	if runtime.GOOS == "windows" {
		return "echo " + msg + " & exit /b 1"
	}
	return "echo " + msg + " && false"
}

func sleepCmd() string {
	if runtime.GOOS == "windows" {
		return "for /L %i in (1,1,50000000) do @rem"
	}
	return "sleep 5"
}

func TestGateRunner_Verify(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		cmds           []string
		maxRounds      int
		timeoutSec     int
		wantDecisions  []Decision
		wantPassedLast bool
		wantTimeoutMsg bool
	}{
		{
			name:           "AC-03 passes when test_cmd exits 0 and writes evidence",
			cmds:           []string{okCmd()},
			maxRounds:      5,
			timeoutSec:     10,
			wantDecisions:  []Decision{DecisionPass},
			wantPassedLast: true,
		},
		{
			name:           "AC-04 triggers STOP_CIRCUIT_BREAKER on consecutive identical error",
			cmds:           []string{failCmd("identical-failure"), failCmd("identical-failure")},
			maxRounds:      5,
			timeoutSec:     10,
			wantDecisions:  []Decision{DecisionRetry, DecisionStopCircuitBreaker},
			wantPassedLast: false,
		},
		{
			name:           "AC-04b clears LastErrorHash on PASS so non-consecutive identical error retries",
			cmds:           []string{failCmd("same-err"), okCmd(), failCmd("same-err")},
			maxRounds:      5,
			timeoutSec:     10,
			wantDecisions:  []Decision{DecisionRetry, DecisionPass, DecisionRetry},
			wantPassedLast: false,
		},
		{
			name:           "AC-05 triggers STOP_MAX_ROUNDS when max_rounds reached",
			cmds:           []string{failCmd("err-1"), failCmd("err-2")},
			maxRounds:      2,
			timeoutSec:     10,
			wantDecisions:  []Decision{DecisionRetry, DecisionStopMaxRounds},
			wantPassedLast: false,
		},
		{
			name:           "AC-06 aborts command on timeout_sec",
			cmds:           []string{sleepCmd()},
			maxRounds:      5,
			timeoutSec:     1,
			wantDecisions:  []Decision{DecisionRetry},
			wantPassedLast: false,
			wantTimeoutMsg: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			seedRequiredDocs(t, dir)
			cfg := config.DefaultConfig()
			cfg.Gates.LintCmd = ""
			cfg.Gates.Stages = nil
			cfg.Gates.TimeoutSec = tt.timeoutSec
			cfg.CircuitBreaker.MaxRounds = tt.maxRounds
			cfg.CircuitBreaker.StopOnSameError = true

			runner := NewGateRunner(dir, cfg, nil)
			var lastRes *VerifyResult
			start := time.Now()
			for i, c := range tt.cmds {
				cfg.Gates.TestCmd = c
				res, err := runner.Verify(context.Background(), "task")
				require.NoError(t, err)
				require.Equal(t, tt.wantDecisions[i], res.Decision)
				lastRes = res
			}
			elapsed := time.Since(start)

			require.Equal(t, tt.wantPassedLast, lastRes.Passed)
			_, err := os.Stat(state.EvidencePath(dir, "task"))
			require.NoError(t, err)

			if tt.wantTimeoutMsg {
				require.Contains(t, lastRes.ErrorTail, "command timed out")
				require.Less(t, elapsed, 4*time.Second)
			}
		})
	}
}

func TestExtractCommandBinary(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		cmd  string
		want string
	}{
		{name: "simple go command", cmd: "go test ./...", want: "go"},
		{name: "env prefix stripped", cmd: "CGO_ENABLED=1 BASE_URL=http://localhost go test ./...", want: "go"},
		{name: "empty command", cmd: "   ", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, extractCommandBinary(tt.cmd))
		})
	}
}

func TestGateRunner_MultiStagePipelineAndPatchLoopContinue(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	seedRequiredDocs(t, dir)
	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.CircuitBreaker.MaxRounds = 4
	cfg.CircuitBreaker.StopOnSameError = true
	cfg.Gates.Stages = []config.StageConfig{
		{Name: "unit", Cmd: okCmd(), ContinueOnFail: false},
		{Name: "mock", Cmd: failCmd("mock-oscillation"), ContinueOnFail: true},
		{Name: "smoke", Cmd: okCmd(), ContinueOnFail: false},
	}

	runner := NewGateRunner(dir, cfg, nil)

	// Stage 1: unit passes -> STAGE_PASSED -> next stage mock
	r1, err := runner.Verify(context.Background(), "pipe-task")
	require.NoError(t, err)
	require.Equal(t, "unit", r1.Stage)
	require.Equal(t, DecisionStagePassed, r1.Decision)
	require.Equal(t, "mock", r1.NextStage)

	// Stage 2 (mock) round 1 fails -> RETRY
	r2, err := runner.Verify(context.Background(), "pipe-task")
	require.NoError(t, err)
	require.Equal(t, "mock", r2.Stage)
	require.Equal(t, DecisionRetry, r2.Decision)

	// Stage 2 (mock) round 2 same error -> patch-loop rollback & advance to smoke
	r3, err := runner.Verify(context.Background(), "pipe-task")
	require.NoError(t, err)
	require.Equal(t, "mock", r3.Stage)
	require.Equal(t, DecisionStageRolledBack, r3.Decision)
	require.True(t, r3.RolledBack)
	require.Equal(t, "smoke", r3.NextStage)

	// Stage 3 (smoke) passes -> PASS & generates REPORT.md
	r4, err := runner.Verify(context.Background(), "pipe-task")
	require.NoError(t, err)
	require.Equal(t, "smoke", r4.Stage)
	require.Equal(t, DecisionPass, r4.Decision)
	require.NotEmpty(t, r4.ReportFile)

	rawReport, err := os.ReadFile(r4.ReportFile)
	require.NoError(t, err)
	reportText := string(rawReport)
	require.Contains(t, reportText, "66%")
	require.Contains(t, reportText, "`mock`")
	require.Contains(t, reportText, "不输出任何建议方案")
}

func TestIsEmptyTestRun(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		out  string
		want bool
	}{
		{name: "blank shell output is not flagged", out: "", want: false},
		{name: "go all packages no test files", out: "?   \tpkg/a\t[no test files]\n?   \tpkg/b\t[no test files]\n", want: true},
		{name: "go all packages no tests to run", out: "testing: warning: no tests to run\nPASS\nok  \tpkg/a\t0.1s [no tests to run]\n", want: true},
		{name: "go verbose warning no tests to run without brackets", out: "testing: warning: no tests to run\nPASS\n", want: true},
		{name: "go mixed packages with real pass is not empty", out: "?   \tpkg/a\t[no test files]\n=== RUN TestFoo\n--- PASS: TestFoo (0.00s)\nPASS\nok  \tpkg/b\t0.2s\n", want: false},
		{name: "go passing test printing 0 passing is not empty", out: "=== RUN TestFoo\n0 passing\n--- PASS: TestFoo (0.00s)\nPASS\n", want: false},
		{name: "pytest collected 0 items", out: "collected 0 items\nno tests ran in 0.01s\n", want: true},
		{name: "rust running 0 tests", out: "running 0 tests\ntest result: ok. 0 passed; 0 failed;\n", want: true},
		{name: "rust unit tests pass with 0 doc-tests is not empty", out: "running 2 tests\ntest result: ok. 2 passed; 0 failed;\nDoc-tests foo\nrunning 0 tests\ntest result: ok. 0 passed; 0 failed;\n", want: false},
		{name: "jest no tests found", out: "No tests found, exiting with code 0\n", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, isEmptyTestRun(tt.out))
		})
	}
}

func TestGateRunner_EmptyTestRunGuardAndAllowEmpty(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	seedRequiredDocs(t, dir)

	emptyCmd := "echo ?   pkg/a [no test files]"
	if runtime.GOOS != "windows" {
		emptyCmd = "printf '?   pkg/a [no test files]\\n'"
	}

	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.Stages = []config.StageConfig{
		{Name: "smoke", Cmd: emptyCmd, AllowEmpty: false},
	}

	res, err := NewGateRunner(dir, cfg, nil).Verify(context.Background(), "empty-guard")
	require.NoError(t, err)
	require.False(t, res.Passed)
	require.Equal(t, DecisionRetry, res.Decision)
	require.Contains(t, res.ErrorTail, "[empty test run]")

	cfg.Gates.Stages[0].AllowEmpty = true
	res2, err := NewGateRunner(dir, cfg, nil).Verify(context.Background(), "empty-allowed")
	require.NoError(t, err)
	require.True(t, res2.Passed)
	require.Equal(t, DecisionPass, res2.Decision)
}

func TestHardStopPrecedesOptionalStageAdvance(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	seedRequiredDocs(t, dir)
	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.CircuitBreaker.StopOnSameError = false
	cfg.CircuitBreaker.MaxRounds = 3
	cfg.Gates.Stages = []config.StageConfig{
		{Name: "mock", Cmd: failCmd("same"), ContinueOnFail: true},
		{Name: "unit", Cmd: okCmd()},
	}
	r := NewGateRunner(dir, cfg, nil)
	for i, decision := range []Decision{DecisionRetry, DecisionRetry, DecisionStopCircuitBreaker} {
		res, err := r.Verify(t.Context(), "optional")
		require.NoError(t, err)
		require.Equal(t, decision, res.Decision)
		require.Equal(t, "mock", res.CurrentPhase)
		require.Empty(t, res.NextStage)
		require.Equal(t, i+1, res.BreakerState.ConsecutiveSameError)
	}
}

func TestCheckMergeReady(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	seedRequiredDocs(t, dir)

	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.Stages = []config.StageConfig{
		{Name: "unit", Cmd: okCmd(), ContinueOnFail: false},
		{Name: "mock", Cmd: okCmd(), ContinueOnFail: true},
		{Name: "e2e", Cmd: okCmd(), ContinueOnFail: false},
	}
	raw, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.ConfigPath(dir), raw, 0o644))

	// Initially all stages pending -> merge blocked.
	err = CheckMergeReady(dir, "merge-task")
	require.Error(t, err)
	require.Contains(t, err.Error(), "unit=pending")

	// Partial progress (only unit passed) -> merge still blocked.
	ev := &state.Evidence{
		TaskName: "merge-task",
		Stages: map[string]*state.StageState{
			"unit": {Name: "unit", Status: state.StagePassed},
			"mock": {Name: "mock", Status: state.StageRolledBack},
			"e2e":  {Name: "e2e", Status: state.StagePending},
		},
	}
	require.NoError(t, state.Save(dir, "merge-task", ev))
	err = CheckMergeReady(dir, "merge-task")
	require.Error(t, err)
	require.Contains(t, err.Error(), "e2e=pending")

	// Blocking stages passed + non-blocking stage rolled_back, but REPORT.md missing -> merge blocked.
	ev.Stages["e2e"].Status = state.StagePassed
	require.NoError(t, state.Save(dir, "merge-task", ev))
	err = CheckMergeReady(dir, "merge-task")
	require.Error(t, err)
	require.Contains(t, err.Error(), "delivery report not generated")

	// REPORT.md exists -> merge ready!
	require.NoError(t, os.WriteFile(state.ReportPath(dir, "merge-task"), []byte("# Report\n"), 0o644))
	require.NoError(t, CheckMergeReady(dir, "merge-task"))
}

func TestRunDoctor_MissingConfigDoesNotPanic(t *testing.T) {
	t.Parallel()

	rep := RunDoctor(context.Background(), t.TempDir())
	require.False(t, rep.ConfigOK)
	require.NotEmpty(t, rep.ConfigError)
	require.False(t, rep.RequiredDocsOK)
}

func TestGateRunner_RecheckingEarlierStageInvalidatesSubsequentStages(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	seedRequiredDocs(t, dir)
	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.Stages = []config.StageConfig{
		{Name: "unit", Cmd: okCmd()},
		{Name: "e2e", Cmd: okCmd()},
	}

	runner := NewGateRunner(dir, cfg, nil)

	// Pass unit, then e2e -> pipeline PASS.
	r1, err := runner.Verify(context.Background(), "recheck-multi")
	require.NoError(t, err)
	require.Equal(t, DecisionStagePassed, r1.Decision)
	require.Equal(t, "e2e", r1.NextStage)

	r2, err := runner.Verify(context.Background(), "recheck-multi")
	require.NoError(t, err)
	require.Equal(t, DecisionPass, r2.Decision)

	// Re-verify unit explicitly: e2e must be invalidated so unit returns STAGE_PASSED, not PASS.
	r3, err := runner.VerifyStage(context.Background(), "recheck-multi", "unit")
	require.NoError(t, err)
	require.Equal(t, DecisionStagePassed, r3.Decision)
	require.Equal(t, "e2e", r3.NextStage)

	ev, err := state.Load(dir, "recheck-multi")
	require.NoError(t, err)
	require.Equal(t, state.StagePassed, ev.Stages["unit"].Status)
	require.Equal(t, state.StagePending, ev.Stages["e2e"].Status)

	// Running e2e now completes the pipeline.
	r4, err := runner.Verify(context.Background(), "recheck-multi")
	require.NoError(t, err)
	require.Equal(t, "e2e", r4.Stage)
	require.Equal(t, DecisionPass, r4.Decision)
}

func TestGateRunner_PendingEarlierStageStillInvalidatesLaterPassedStage(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	seedRequiredDocs(t, dir)
	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.Stages = []config.StageConfig{
		{Name: "unit", Cmd: okCmd()},
		{Name: "e2e", Cmd: okCmd()},
	}

	runner := NewGateRunner(dir, cfg, nil)

	// Explicitly pass e2e while unit is still pending and VerifiedCommit is empty.
	r1, err := runner.VerifyStage(context.Background(), "out-of-order", "e2e")
	require.NoError(t, err)
	require.Equal(t, DecisionStagePassed, r1.Decision)
	require.Equal(t, "unit", r1.NextStage)

	// Running unit must invalidate e2e so unit returns STAGE_PASSED instead of PASS.
	r2, err := runner.Verify(context.Background(), "out-of-order")
	require.NoError(t, err)
	require.Equal(t, "unit", r2.Stage)
	require.Equal(t, DecisionStagePassed, r2.Decision)
	require.Equal(t, "e2e", r2.NextStage)

	ev, err := state.Load(dir, "out-of-order")
	require.NoError(t, err)
	require.Equal(t, state.StagePending, ev.Stages["e2e"].Status)
}

type fakeSandbox struct {
	head         string
	changedFiles []string
	checkpoints  int
}

func (f *fakeSandbox) HeadCommit(_ context.Context, _ string) (string, error) {
	return f.head, nil
}

func (f *fakeSandbox) GuardProtected(_ context.Context, _ string, _ []string) ([]string, error) {
	return nil, nil
}

func (f *fakeSandbox) ChangedFiles(_ context.Context, _, _ string) ([]string, error) {
	return f.changedFiles, nil
}

func (f *fakeSandbox) Checkpoint(_ context.Context, _, _ string) error {
	f.checkpoints++
	return nil
}

func (f *fakeSandbox) RollbackToCommit(_ context.Context, _, _ string) error {
	return nil
}

func (f *fakeSandbox) FileHistory(_ context.Context, _, _, _ string) (bool, string) {
	return false, ""
}

func TestGateRunner_EnforcesAllowedWriteSetWithFakeSandbox(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	seedRequiredDocs(t, dir)
	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.Stages = []config.StageConfig{{Name: "dag", Cmd: okCmd()}}

	sb := &fakeSandbox{
		head:         "deadbeef",
		changedFiles: []string{"pkg/other/leak.go"},
	}
	runner := NewGateRunner(dir, cfg, sb)
	runner.AllowedWriteSet = []string{"pkg/allowed/"}

	res, err := runner.Verify(context.Background(), "ws-task")
	require.NoError(t, err)
	require.False(t, res.Passed)
	require.Equal(t, "write_set", res.FailureKind)
	require.Contains(t, res.ErrorTail, "pkg/other/leak.go")
	require.Equal(t, 0, sb.checkpoints)

	// Moving edits inside AllowedWriteSet lets the gate pass.
	sb.changedFiles = []string{"pkg/allowed/ok.go"}
	res2, err := runner.Verify(context.Background(), "ws-task")
	require.NoError(t, err)
	require.True(t, res2.Passed)
	require.Equal(t, DecisionPass, res2.Decision)
	require.Equal(t, 1, sb.checkpoints)
}
