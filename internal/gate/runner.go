package gate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/artisticbones/workflows/internal/config"
	"github.com/artisticbones/workflows/internal/sandbox"
	"github.com/artisticbones/workflows/internal/state"
)

// Decision is the deterministic verdict emitted by the gate runner.
type Decision string

const (
	DecisionPass               Decision = "PASS"
	DecisionRetry              Decision = "RETRY"
	DecisionStopCircuitBreaker Decision = "STOP_CIRCUIT_BREAKER"
	DecisionStopMaxRounds      Decision = "STOP_MAX_ROUNDS"
)

// VerifyResult holds the structured evidence for one verification round.
type VerifyResult struct {
	Round            int      `json:"round"`
	Decision         Decision `json:"decision"`
	Passed           bool     `json:"passed"`
	FailureCount     int      `json:"failure_count"`
	ErrorHash        string   `json:"error_hash"`
	ErrorTail        string   `json:"error_tail"`
	ViolatedFiles    []string `json:"violated_files"`
	RolledBack       bool     `json:"rolled_back"`
	ActionableAdvice string   `json:"actionable_advice"`
}

// Runner is the deterministic verification engine.
type Runner interface {
	Verify(ctx context.Context, taskName string) (*VerifyResult, error)
}

// GateRunner implements Runner using config, sandbox, and evidence store.
type GateRunner struct {
	WorkDir string
	StateDir string
	Config  *config.Config
	Sandbox sandbox.Manager
}

// NewGateRunner constructs a GateRunner. StateDir defaults to WorkDir if empty.
func NewGateRunner(workDir string, cfg *config.Config, sb sandbox.Manager) *GateRunner {
	return &GateRunner{
		WorkDir:  workDir,
		StateDir: workDir,
		Config:   cfg,
		Sandbox:  sb,
	}
}

// Verify runs protected-file guard, lint_cmd, test_cmd, error hashing, and circuit breakers.
func (r *GateRunner) Verify(ctx context.Context, taskName string) (*VerifyResult, error) {
	ev, err := state.Load(r.StateDir, taskName)
	if err != nil {
		return nil, fmt.Errorf("load state: %w", err)
	}
	round := ev.CurrentRound + 1

	var violated []string
	if r.Sandbox != nil && len(r.Config.Gates.ProtectedRegex) > 0 {
		violated, err = r.Sandbox.GuardProtected(ctx, r.WorkDir, r.Config.Gates.ProtectedRegex)
		if err != nil {
			return nil, fmt.Errorf("guard protected files: %w", err)
		}
	}

	timeout := time.Duration(r.Config.Gates.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 120 * time.Second
	}

	var combined strings.Builder
	passed := true

	if lint := strings.TrimSpace(r.Config.Gates.LintCmd); lint != "" {
		out, err := runShell(ctx, r.WorkDir, lint, timeout)
		combined.WriteString(out)
		if err != nil {
			passed = false
			combined.WriteString("\n[lint error] " + err.Error() + "\n")
		}
	}

	if passed {
		if testCmd := strings.TrimSpace(r.Config.Gates.TestCmd); testCmd != "" {
			out, err := runShell(ctx, r.WorkDir, testCmd, timeout)
			combined.WriteString(out)
			if err != nil {
				passed = false
				combined.WriteString("\n[test error] " + err.Error() + "\n")
			}
		}
	}

	res := &VerifyResult{
		Round:         round,
		Passed:        passed,
		ViolatedFiles: violated,
	}
	if res.ViolatedFiles == nil {
		res.ViolatedFiles = []string{}
	}

	if passed {
		res.Decision = DecisionPass
		res.ActionableAdvice = "All deterministic gates passed. You may finish and report."
	} else {
		rawOut := combined.String()
		res.ErrorTail = tailLines(rawOut, 80)
		res.ErrorHash = hashNormalized(res.ErrorTail)
		res.FailureCount = countFailures(rawOut)

		switch {
		case r.Config.CircuitBreaker.StopOnSameError && ev.LastErrorHash != "" && res.ErrorHash == ev.LastErrorHash:
			res.Decision = DecisionStopCircuitBreaker
			res.ActionableAdvice = "Same error hash detected in consecutive rounds. Stop immediately and escalate to human."
		case round >= r.Config.CircuitBreaker.MaxRounds:
			res.Decision = DecisionStopMaxRounds
			res.ActionableAdvice = "Max rounds reached without passing gates. Stop immediately and escalate to human."
		default:
			res.Decision = DecisionRetry
			res.ActionableAdvice = "Fix the implementation errors shown in error_tail without modifying protected test/spec files, then call verify again."
		}

		if ev.BestFailureCount < 0 || res.FailureCount < ev.BestFailureCount {
			ev.BestFailureCount = res.FailureCount
		}
		ev.LastErrorHash = res.ErrorHash
	}

	ev.CurrentRound = round
	ev.History = append(ev.History, state.RoundRecord{
		Round:         round,
		Decision:      string(res.Decision),
		Passed:        res.Passed,
		FailureCount:  res.FailureCount,
		ErrorHash:     res.ErrorHash,
		ViolatedFiles: res.ViolatedFiles,
		RolledBack:    res.RolledBack,
	})

	if err := state.Save(r.StateDir, taskName, ev); err != nil {
		return nil, fmt.Errorf("save state: %w", err)
	}
	return res, nil
}

func runShell(ctx context.Context, dir, command string, timeout time.Duration) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(runCtx, "cmd", "/C", command)
	} else {
		cmd = exec.CommandContext(runCtx, "sh", "-c", command)
	}
	cmd.Dir = dir
	cmd.WaitDelay = 500 * time.Millisecond
	setupProcessGroup(cmd)
	cmd.Cancel = func() error {
		return killProcessTree(cmd.Process)
	}

	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf

	err := cmd.Run()
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return buf.String(), fmt.Errorf("command timed out after %s: %w", timeout, runCtx.Err())
	}
	return buf.String(), err
}

func tailLines(s string, maxLines int) string {
	normalized := strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(strings.TrimRight(normalized, "\n"), "\n")
	if len(lines) <= maxLines {
		return strings.Join(lines, "\n")
	}
	return strings.Join(lines[len(lines)-maxLines:], "\n")
}

var timingRe = regexp.MustCompile(`\d+\.\d+s`)

func hashNormalized(s string) string {
	clean := timingRe.ReplaceAllString(s, "X.Xs")
	sum := sha256.Sum256([]byte(clean))
	return hex.EncodeToString(sum[:])
}

var (
	goTestFailRe  = regexp.MustCompile(`--- FAIL:`)
	goPkgFailRe   = regexp.MustCompile(`(?m)^FAIL\t`)
	otherFailRes  = []*regexp.Regexp{
		regexp.MustCompile(`AssertionError`),
		regexp.MustCompile(`\bFAILED\b`),
	}
)

func countFailures(s string) int {
	total := len(goTestFailRe.FindAllStringIndex(s, -1))
	if total == 0 {
		total += len(goPkgFailRe.FindAllStringIndex(s, -1))
	}
	for _, re := range otherFailRes {
		total += len(re.FindAllStringIndex(s, -1))
	}
	if total == 0 {
		return 1
	}
	return total
}
