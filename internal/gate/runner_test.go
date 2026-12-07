package gate

import (
	"context"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/artisticbones/workflows/internal/config"
	"github.com/artisticbones/workflows/internal/state"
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

	t.Run("AC-03 passes when test_cmd exits 0 and writes evidence", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		cfg := config.DefaultConfig()
		cfg.Gates.LintCmd = ""
		cfg.Gates.TestCmd = okCmd()

		runner := NewGateRunner(dir, cfg, nil)
		res, err := runner.Verify(context.Background(), "task-pass")
		if err != nil {
			t.Fatalf("Verify() error = %v", err)
		}
		if !res.Passed || res.Decision != DecisionPass {
			t.Fatalf("got Passed=%v Decision=%s, want true/PASS", res.Passed, res.Decision)
		}
		if _, err := os.Stat(state.EvidencePath(dir, "task-pass")); err != nil {
			t.Fatalf("expected evidence.json written: %v", err)
		}
	})

	t.Run("AC-04 triggers STOP_CIRCUIT_BREAKER on consecutive identical error", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		cfg := config.DefaultConfig()
		cfg.Gates.LintCmd = ""
		cfg.Gates.TestCmd = failCmd("identical-failure-output")
		cfg.CircuitBreaker.MaxRounds = 5
		cfg.CircuitBreaker.StopOnSameError = true

		runner := NewGateRunner(dir, cfg, nil)

		r1, err := runner.Verify(context.Background(), "task-cb")
		if err != nil {
			t.Fatalf("round 1 Verify() error = %v", err)
		}
		if r1.Decision != DecisionRetry {
			t.Fatalf("round 1 Decision = %s, want RETRY", r1.Decision)
		}

		r2, err := runner.Verify(context.Background(), "task-cb")
		if err != nil {
			t.Fatalf("round 2 Verify() error = %v", err)
		}
		if r2.Decision != DecisionStopCircuitBreaker {
			t.Fatalf("round 2 Decision = %s, want STOP_CIRCUIT_BREAKER", r2.Decision)
		}
	})

	t.Run("AC-05 triggers STOP_MAX_ROUNDS when max_rounds reached", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		cfg := config.DefaultConfig()
		cfg.Gates.LintCmd = ""
		cfg.CircuitBreaker.MaxRounds = 2
		cfg.CircuitBreaker.StopOnSameError = true

		runner := NewGateRunner(dir, cfg, nil)

		cfg.Gates.TestCmd = failCmd("error-round-1")
		r1, err := runner.Verify(context.Background(), "task-max")
		if err != nil {
			t.Fatalf("round 1 Verify() error = %v", err)
		}
		if r1.Decision != DecisionRetry {
			t.Fatalf("round 1 Decision = %s, want RETRY", r1.Decision)
		}

		cfg.Gates.TestCmd = failCmd("error-round-2")
		r2, err := runner.Verify(context.Background(), "task-max")
		if err != nil {
			t.Fatalf("round 2 Verify() error = %v", err)
		}
		if r2.Decision != DecisionStopMaxRounds {
			t.Fatalf("round 2 Decision = %s, want STOP_MAX_ROUNDS", r2.Decision)
		}
	})

	t.Run("AC-06 aborts command on timeout_sec", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		cfg := config.DefaultConfig()
		cfg.Gates.LintCmd = ""
		cfg.Gates.TimeoutSec = 1
		cfg.Gates.TestCmd = sleepCmd()

		runner := NewGateRunner(dir, cfg, nil)
		start := time.Now()
		res, err := runner.Verify(context.Background(), "task-timeout")
		elapsed := time.Since(start)

		if err != nil {
			t.Fatalf("Verify() error = %v", err)
		}
		if res.Passed || res.Decision == DecisionPass {
			t.Fatalf("expected non-PASS on timeout, got %+v", res)
		}
		if !strings.Contains(res.ErrorTail, "command timed out") {
			t.Fatalf("expected timeout message in ErrorTail, got %q", res.ErrorTail)
		}
		if elapsed > 4*time.Second {
			t.Fatalf("timeout took too long: %v", elapsed)
		}
	})
}
