package gate

import (
	"context"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/state"
)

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
