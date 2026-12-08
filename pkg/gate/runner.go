// Package gate runs deterministic multi-stage verification, patch-loop detection, and rollbacks.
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
	"slices"
	"strings"
	"time"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/report"
	"github.com/artisticbones/workflows/pkg/sandbox"
	"github.com/artisticbones/workflows/pkg/state"
)

// Decision is the deterministic verdict emitted by the gate runner.
type Decision string

const (
	// DecisionPass indicates all configured pipeline stages passed.
	DecisionPass Decision = "PASS"
	// DecisionStagePassed indicates the current stage passed and the next stage is ready.
	DecisionStagePassed Decision = "STAGE_PASSED"
	// DecisionStageRolledBack indicates a non-blocking stage hit a patch-loop, rolled back, and advanced.
	DecisionStageRolledBack Decision = "STAGE_ROLLED_BACK"
	// DecisionRetry indicates the current stage failed and another fix round is allowed.
	DecisionRetry Decision = "RETRY"
	// DecisionStopCircuitBreaker indicates a patch-loop on a blocking stage halted the pipeline.
	DecisionStopCircuitBreaker Decision = "STOP_CIRCUIT_BREAKER"
	// DecisionStopMaxRounds indicates the stage reached max_rounds and halted the pipeline.
	DecisionStopMaxRounds Decision = "STOP_MAX_ROUNDS"
)

// VerifyResult holds the structured evidence for one verification round.
type VerifyResult struct {
	Stage            string   `json:"stage"`
	NextStage        string   `json:"next_stage,omitempty"`
	Round            int      `json:"round"`
	Decision         Decision `json:"decision"`
	Passed           bool     `json:"passed"`
	FailureCount     int      `json:"failure_count"`
	ErrorHash        string   `json:"error_hash"`
	ErrorTail        string   `json:"error_tail"`
	ViolatedFiles    []string `json:"violated_files"`
	RolledBack       bool     `json:"rolled_back"`
	RollbackReason   string   `json:"rollback_reason,omitempty"`
	ReportFile       string   `json:"report_file,omitempty"`
	ActionableAdvice string   `json:"actionable_advice"`
}

// GateRunner executes deterministic multi-stage verification with patch-loop rollback.
type GateRunner struct {
	WorkDir string
	Config  *config.Config
	Sandbox sandbox.Manager
}

// NewGateRunner constructs a GateRunner anchored at workDir.
func NewGateRunner(workDir string, cfg *config.Config, sb sandbox.Manager) *GateRunner {
	return &GateRunner{
		WorkDir: workDir,
		Config:  cfg,
		Sandbox: sb,
	}
}

// Verify runs the current active stage in the configured pipeline.
func (r *GateRunner) Verify(ctx context.Context, taskName string) (*VerifyResult, error) {
	return r.VerifyStage(ctx, taskName, "")
}

// VerifyStage runs a specific stage (or the current active stage if stageName is empty).
func (r *GateRunner) VerifyStage(ctx context.Context, taskName, stageName string) (*VerifyResult, error) {
	ev, err := state.Load(r.WorkDir, taskName)
	if err != nil {
		return nil, fmt.Errorf("load state: %w", err)
	}

	stages := r.Config.Gates.EffectiveStages()
	if len(stages) == 0 {
		return nil, fmt.Errorf("no verification stages or test_cmd configured")
	}

	stageIdx, stageCfg, err := selectStage(stages, ev.CurrentStageIndex, stageName)
	if err != nil {
		return nil, err
	}
	st := ev.Stage(stageCfg.Name)

	// Record task base commit and stage-entry checkpoint commit once.
	if r.Sandbox != nil {
		if ev.BaseCommit == "" {
			if head, headErr := r.Sandbox.HeadCommit(ctx, r.WorkDir); headErr == nil {
				ev.BaseCommit = head
			}
		}
		if st.EntryCommit == "" {
			if head, headErr := r.Sandbox.HeadCommit(ctx, r.WorkDir); headErr == nil {
				st.EntryCommit = head
			}
		}
	}

	ev.CurrentRound++
	st.Round++

	var violated []string
	if r.Sandbox != nil && len(r.Config.Gates.ProtectedRegex) > 0 {
		violated, err = r.Sandbox.GuardProtected(ctx, r.WorkDir, r.Config.Gates.ProtectedRegex)
		if err != nil {
			return nil, fmt.Errorf("guard protected files: %w", err)
		}
	}

	var touchedFiles []string
	if r.Sandbox != nil {
		if files, chErr := r.Sandbox.ChangedFiles(ctx, r.WorkDir, st.EntryCommit); chErr == nil {
			touchedFiles = files
			st.AllTouchedFiles = mergeUnique(st.AllTouchedFiles, files)
		}
	}

	timeout := r.Config.Gates.Timeout()
	var combined strings.Builder
	passed := true

	if lint := strings.TrimSpace(r.Config.Gates.LintCmd); lint != "" && stageIdx == 0 {
		out, runErr := runShell(ctx, r.WorkDir, lint, timeout)
		combined.WriteString(out)
		if runErr != nil {
			passed = false
			combined.WriteString("\n[lint error] " + runErr.Error() + "\n")
		}
	}

	if passed {
		if cmdStr := strings.TrimSpace(stageCfg.Cmd); cmdStr != "" {
			out, runErr := runShell(ctx, r.WorkDir, cmdStr, timeout)
			combined.WriteString(out)
			if runErr != nil {
				passed = false
				combined.WriteString("\n[stage error] " + runErr.Error() + "\n")
			}
		}
	}

	res := &VerifyResult{
		Stage:         stageCfg.Name,
		Round:         st.Round,
		Passed:        passed,
		ViolatedFiles: violated,
	}
	if res.ViolatedFiles == nil {
		res.ViolatedFiles = []string{}
	}

	generateReport := false

	if passed {
		st.Status = state.StagePassed
		st.ErrorHashes = nil
		st.LastTouchedFiles = nil
		ev.LastErrorHash = ""
		if r.Sandbox != nil {
			_ = r.Sandbox.Checkpoint(ctx, r.WorkDir, fmt.Sprintf("loop: stage %s passed", stageCfg.Name))
		}
		if stageIdx+1 < len(stages) && stageName == "" {
			ev.CurrentStageIndex = stageIdx + 1
			res.Decision = DecisionStagePassed
			res.NextStage = stages[stageIdx+1].Name
			res.ActionableAdvice = fmt.Sprintf("Stage %q passed. Proceed to next stage %q.", stageCfg.Name, res.NextStage)
		} else {
			ev.CurrentStageIndex = len(stages)
			res.Decision = DecisionPass
			res.ActionableAdvice = "All pipeline stages passed. Report generated."
			generateReport = true
		}
	} else {
		rawOut := combined.String()
		res.ErrorTail = tailLines(rawOut, 80)
		res.ErrorHash = hashNormalized(res.ErrorTail)
		res.FailureCount = countFailures(rawOut)
		st.LastErrorTail = res.ErrorTail

		patchLoopReason := detectPatchLoop(st, r.Config.CircuitBreaker, res.ErrorHash, res.FailureCount, touchedFiles)
		hitMaxRounds := st.Round >= r.Config.CircuitBreaker.MaxRounds

		if patchLoopReason != "" || hitMaxRounds {
			reason := patchLoopReason
			if reason == "" {
				reason = fmt.Sprintf("MAX_ROUNDS_EXCEEDED (%d/%d)", st.Round, r.Config.CircuitBreaker.MaxRounds)
			}
			if r.Sandbox != nil && st.EntryCommit != "" {
				if rbErr := r.Sandbox.RollbackToCommit(ctx, r.WorkDir, st.EntryCommit); rbErr != nil {
					return nil, fmt.Errorf("rollback stage %s to %s: %w", stageCfg.Name, st.EntryCommit, rbErr)
				}
			}
			st.Status = state.StageRolledBack
			st.RollbackReason = reason
			res.RolledBack = true
			res.RollbackReason = reason

			if stageCfg.ContinueOnFail && stageIdx+1 < len(stages) && stageName == "" {
				ev.CurrentStageIndex = stageIdx + 1
				res.Decision = DecisionStageRolledBack
				res.NextStage = stages[stageIdx+1].Name
				res.ActionableAdvice = fmt.Sprintf("Stage %q rolled back (%s). Recorded for human decision; continue to stage %q.", stageCfg.Name, reason, res.NextStage)
			} else {
				if patchLoopReason != "" {
					res.Decision = DecisionStopCircuitBreaker
				} else {
					res.Decision = DecisionStopMaxRounds
				}
				res.ActionableAdvice = fmt.Sprintf("Stage %q rolled back (%s). Pipeline stopped and report generated for human decision.", stageCfg.Name, reason)
				generateReport = true
			}
		} else {
			res.Decision = DecisionRetry
			res.ActionableAdvice = fmt.Sprintf("Fix errors in stage %q shown in error_tail, then call verify again.", stageCfg.Name)
		}

		if st.BestFailureCount < 0 || res.FailureCount < st.BestFailureCount {
			st.BestFailureCount = res.FailureCount
		}
		st.ErrorHashes = append(st.ErrorHashes, res.ErrorHash)
		st.LastTouchedFiles = touchedFiles
		ev.LastErrorHash = res.ErrorHash
	}

	ev.History = append(ev.History, state.RoundRecord{
		Stage:         stageCfg.Name,
		Round:         st.Round,
		Decision:      string(res.Decision),
		Passed:        res.Passed,
		FailureCount:  res.FailureCount,
		ErrorHash:     res.ErrorHash,
		TouchedFiles:  touchedFiles,
		ViolatedFiles: res.ViolatedFiles,
		RolledBack:    res.RolledBack,
	})

	if err := state.Save(r.WorkDir, taskName, ev); err != nil {
		return nil, fmt.Errorf("save state: %w", err)
	}

	if generateReport {
		rep, repErr := report.Generate(ctx, r.WorkDir, taskName, r.Config, r.Sandbox)
		if repErr != nil {
			return nil, fmt.Errorf("generate report: %w", repErr)
		}
		res.ReportFile = rep.ReportFile
	}

	return res, nil
}

func detectPatchLoop(st *state.StageState, cb config.CircuitBreakerConfig, errorHash string, failureCount int, touchedFiles []string) string {
	if cb.StopOnSameError && slices.Contains(st.ErrorHashes, errorHash) {
		return "PATCH_LOOP_OSCILLATION (repeated error hash in stage history)"
	}
	if cb.RollbackOnRegression && st.BestFailureCount >= 0 && failureCount > st.BestFailureCount {
		return fmt.Sprintf("PATCH_LOOP_REGRESSION (failures increased from %d to %d)", st.BestFailureCount, failureCount)
	}
	if len(touchedFiles) > 0 && slices.Equal(st.LastTouchedFiles, touchedFiles) && st.BestFailureCount >= 0 && failureCount >= st.BestFailureCount {
		return fmt.Sprintf("PATCH_LOOP_SAME_FILES (repeated edits to %v without reducing failures)", touchedFiles)
	}
	return ""
}

func selectStage(stages []config.StageConfig, currentIdx int, explicitName string) (int, config.StageConfig, error) {
	if explicitName != "" {
		for i, s := range stages {
			if s.Name == explicitName {
				return i, s, nil
			}
		}
		return -1, config.StageConfig{}, fmt.Errorf("stage %q not found in config", explicitName)
	}
	if currentIdx >= len(stages) {
		currentIdx = len(stages) - 1
	}
	if currentIdx < 0 {
		currentIdx = 0
	}
	return currentIdx, stages[currentIdx], nil
}

func mergeUnique(base, extra []string) []string {
	out := append([]string(nil), base...)
	for _, item := range extra {
		if !slices.Contains(out, item) {
			out = append(out, item)
		}
	}
	return out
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
	goTestFailRe = regexp.MustCompile(`--- FAIL:`)
	goPkgFailRe  = regexp.MustCompile(`(?m)^FAIL\t`)
	otherFailRes = []*regexp.Regexp{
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
