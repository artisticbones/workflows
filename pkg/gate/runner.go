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

	"github.com/artisticbones/workflows/pkg/audit"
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

type patchLoopFinding struct {
	detected bool
	reason   string
}

type stageRunContext struct {
	ev            *state.Evidence
	st            *state.StageState
	stages        []config.StageConfig
	stageIdx      int
	explicitStage string
	res           *VerifyResult
}

func (sc *stageRunContext) stageCfg() config.StageConfig {
	return sc.stages[sc.stageIdx]
}

func (sc *stageRunContext) allStagesCompleted() bool {
	for _, s := range sc.stages {
		st, ok := sc.ev.Stages[s.Name]
		if !ok || (st.Status != state.StagePassed && st.Status != state.StageRolledBack) {
			return false
		}
	}
	return true
}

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
	Sandbox *sandbox.GitManager
}

// NewGateRunner constructs a GateRunner anchored at workDir.
func NewGateRunner(workDir string, cfg *config.Config, sb *sandbox.GitManager) *GateRunner {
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

	tamperViolations, err := r.runTamperCheck(ctx, taskName)
	if err != nil {
		return nil, err
	}

	violated, touchedFiles, err := r.prepareSandboxState(ctx, ev, st)
	if err != nil {
		return nil, err
	}
	for _, tv := range tamperViolations {
		violated = mergeUnique(violated, []string{tv.File})
	}
	if err := r.Config.Gates.ValidateRequiredDocs(r.WorkDir); err != nil {
		return nil, err
	}

	ev.CurrentRound++
	st.Round++

	var (
		rawOut string
		passed bool
	)
	if len(tamperViolations) > 0 {
		passed = false
		rawOut = formatTamperViolations(tamperViolations)
	} else {
		astViolations, astErr := r.runASTCheck(taskName, touchedFiles)
		if astErr != nil {
			return nil, astErr
		}
		if len(astViolations) > 0 {
			passed = false
			rawOut = formatASTViolations(astViolations)
		} else {
			rawOut, passed = r.runStageCommands(ctx, stageIdx, stageCfg)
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

	sc := &stageRunContext{
		ev:            ev,
		st:            st,
		stages:        stages,
		stageIdx:      stageIdx,
		explicitStage: stageName,
		res:           res,
	}

	var generateReport bool
	if passed {
		generateReport, err = r.handleStagePass(ctx, sc)
	} else {
		generateReport, err = r.handleStageFail(ctx, sc, rawOut, touchedFiles)
	}
	if err != nil {
		return nil, err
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

	ev.PendingResume = nil
	if err := state.Save(r.WorkDir, taskName, ev); err != nil {
		return nil, fmt.Errorf("save state: %w", err)
	}

	penalized := len(res.ViolatedFiles) > 0 || res.RolledBack ||
		res.Decision == DecisionStopCircuitBreaker || res.Decision == DecisionStopMaxRounds
	if err := audit.AppendTrajectory(r.WorkDir, audit.TrajectoryEntry{
		TaskID:    taskName,
		Phase:     stageCfg.Name,
		Round:     st.Round,
		ErrorSig:  res.ErrorHash,
		ErrorTail: state.TailLines(res.ErrorTail, 8),
		Reward:    audit.ComputeReward(res.Passed, penalized),
		DiffStat:  formatDiffStat(touchedFiles),
	}); err != nil {
		return nil, fmt.Errorf("append trajectory: %w", err)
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

func (r *GateRunner) runTamperCheck(ctx context.Context, taskName string) ([]TamperViolation, error) {
	baseline, err := LoadProtectedHashes(r.WorkDir, taskName)
	if err != nil {
		return nil, err
	}
	if baseline == nil {
		hashes, err := ComputeProtectedHashes(r.WorkDir, r.Config.Gates.EffectiveProtectedRegex())
		if err != nil {
			return nil, err
		}
		if err := SaveProtectedHashes(r.WorkDir, taskName, hashes); err != nil {
			return nil, err
		}
		return nil, nil
	}
	return VerifyAndRestoreProtected(ctx, r.WorkDir, baseline)
}

func (r *GateRunner) runASTCheck(taskName string, touchedFiles []string) ([]ASTViolation, error) {
	currentSigs, err := SnapshotExportedSignatures(r.WorkDir)
	if err != nil {
		return nil, err
	}
	baselineSigs, err := LoadSignatureBaseline(r.WorkDir, taskName)
	if err != nil {
		return nil, err
	}

	var violations []ASTViolation
	if baselineSigs == nil {
		if err := SaveSignatureBaseline(r.WorkDir, taskName, currentSigs); err != nil {
			return nil, err
		}
	} else {
		violations = append(violations, CompareSignatureBaseline(baselineSigs, currentSigs)...)
	}

	var antiCheat []ASTViolation
	if r.Sandbox != nil {
		if len(touchedFiles) > 0 {
			antiCheat, err = ScanAntiCheat(r.WorkDir, touchedFiles)
			if err != nil {
				return nil, err
			}
		}
	} else {
		antiCheat, err = ScanAntiCheat(r.WorkDir, nil)
		if err != nil {
			return nil, err
		}
	}
	violations = append(violations, antiCheat...)
	return violations, nil
}

func (r *GateRunner) prepareSandboxState(ctx context.Context, ev *state.Evidence, st *state.StageState) ([]string, []string, error) {
	if r.Sandbox == nil {
		return nil, nil, nil
	}
	if ev.BaseCommit == "" || st.EntryCommit == "" {
		head, err := r.Sandbox.HeadCommit(ctx, r.WorkDir)
		if err != nil {
			return nil, nil, fmt.Errorf("record git head commit: %w", err)
		}
		if ev.BaseCommit == "" {
			ev.BaseCommit = head
		}
		if st.EntryCommit == "" {
			st.EntryCommit = head
		}
	}

	var violated []string
	protected := r.Config.Gates.EffectiveProtectedRegex()
	if len(protected) > 0 {
		var err error
		violated, err = r.Sandbox.GuardProtected(ctx, r.WorkDir, protected)
		if err != nil {
			return nil, nil, fmt.Errorf("guard protected files: %w", err)
		}
	}

	touchedFiles, err := r.Sandbox.ChangedFiles(ctx, r.WorkDir, st.EntryCommit)
	if err != nil {
		return nil, nil, fmt.Errorf("collect changed files: %w", err)
	}
	st.AllTouchedFiles = mergeUnique(st.AllTouchedFiles, touchedFiles)
	return violated, touchedFiles, nil
}

func (r *GateRunner) runStageCommands(ctx context.Context, stageIdx int, stageCfg config.StageConfig) (string, bool) {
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
			} else if !stageCfg.AllowEmpty && isEmptyTestRun(out) {
				passed = false
				combined.WriteString("\n[empty test run] stage executed 0 tests (add tests or set allow_empty: true)\n")
			}
		}
	}
	return combined.String(), passed
}

var (
	goPkgOKRe       = regexp.MustCompile(`(?m)^ok\s+\S+`)
	goTestPassRe    = regexp.MustCompile(`--- PASS:`)
	rustPassedRe    = regexp.MustCompile(`test result:\s+ok\.\s+[1-9]\d*\s+passed`)
	rustZeroRe      = regexp.MustCompile(`(?i)\brunning 0 tests\b`)
	emptyTestMarker = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bcollected 0 items\b`),
		regexp.MustCompile(`(?i)\bno tests ran\b`),
		regexp.MustCompile(`(?i)\bno tests found\b`),
		regexp.MustCompile(`(?i)\b0 passing\b`),
	}
)

// isEmptyTestRun detects test-runner outputs that exited 0 without executing any real tests.
func isEmptyTestRun(out string) bool {
	if strings.TrimSpace(out) == "" {
		return false
	}
	// If any Go or Rust test explicitly passed, never treat as empty.
	if goTestPassRe.MatchString(out) || rustPassedRe.MatchString(out) {
		return false
	}
	// Go multi-package output: only empty when no package actually ran tests.
	if strings.Contains(out, "[no test files]") ||
		strings.Contains(out, "[no tests to run]") ||
		strings.Contains(out, "testing: warning: no tests to run") {
		for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
			if goPkgOKRe.MatchString(line) && !strings.Contains(line, "[no tests to run]") {
				return false
			}
		}
		return true
	}
	// Rust cargo test runs multiple sections (unit/integration/doc-tests).
	if rustZeroRe.MatchString(out) {
		return true
	}
	for _, re := range emptyTestMarker {
		if re.MatchString(out) {
			return true
		}
	}
	return false
}

func (r *GateRunner) handleStagePass(ctx context.Context, sc *stageRunContext) (bool, error) {
	stageCfg := sc.stageCfg()
	sc.st.Status = state.StagePassed
	sc.st.ErrorHashes = nil
	sc.st.LastTouchedFiles = nil

	if r.Sandbox != nil {
		if err := r.Sandbox.Checkpoint(ctx, r.WorkDir, fmt.Sprintf("loop: stage %s passed", stageCfg.Name)); err != nil {
			return false, fmt.Errorf("checkpoint stage %s: %w", stageCfg.Name, err)
		}
	}

	if sc.explicitStage != "" && !sc.allStagesCompleted() {
		sc.res.Decision = DecisionStagePassed
		sc.res.ActionableAdvice = fmt.Sprintf("Stage %q passed. Run remaining pipeline stages to complete.", stageCfg.Name)
		return false, nil
	}

	if sc.explicitStage == "" && sc.stageIdx+1 < len(sc.stages) {
		sc.ev.CurrentStageIndex = sc.stageIdx + 1
		sc.res.Decision = DecisionStagePassed
		sc.res.NextStage = sc.stages[sc.stageIdx+1].Name
		sc.res.ActionableAdvice = fmt.Sprintf("Stage %q passed. Proceed to next stage %q.", stageCfg.Name, sc.res.NextStage)
		return false, nil
	}

	sc.ev.CurrentStageIndex = len(sc.stages)
	sc.res.Decision = DecisionPass
	sc.res.ActionableAdvice = "All pipeline stages passed. Report generated."
	return true, nil
}

func (r *GateRunner) handleStageFail(ctx context.Context, sc *stageRunContext, rawOut string, touchedFiles []string) (bool, error) {
	stageCfg := sc.stageCfg()
	sc.res.ErrorTail = state.TailLines(rawOut, 80)
	sc.res.ErrorHash = hashNormalized(sc.res.ErrorTail)
	sc.res.FailureCount = countFailures(rawOut)
	sc.st.LastErrorTail = sc.res.ErrorTail

	finding := detectPatchLoop(sc.st, r.Config.CircuitBreaker, sc.res.ErrorHash, sc.res.FailureCount, touchedFiles)
	hitMaxRounds := sc.st.Round >= r.Config.CircuitBreaker.MaxRounds

	generateReport := false
	if finding.detected || hitMaxRounds {
		reason := finding.reason
		if !finding.detected {
			reason = fmt.Sprintf("MAX_ROUNDS_EXCEEDED (%d/%d)", sc.st.Round, r.Config.CircuitBreaker.MaxRounds)
		}
		if r.Sandbox != nil && sc.st.EntryCommit != "" {
			if err := r.Sandbox.RollbackToCommit(ctx, r.WorkDir, sc.st.EntryCommit); err != nil {
				return false, fmt.Errorf("rollback stage %s to %s: %w", stageCfg.Name, sc.st.EntryCommit, err)
			}
		}
		sc.st.Status = state.StageRolledBack
		sc.st.RollbackReason = reason
		sc.res.RolledBack = true
		sc.res.RollbackReason = reason

		if stageCfg.ContinueOnFail && sc.stageIdx+1 < len(sc.stages) && sc.explicitStage == "" {
			sc.ev.CurrentStageIndex = sc.stageIdx + 1
			sc.res.Decision = DecisionStageRolledBack
			sc.res.NextStage = sc.stages[sc.stageIdx+1].Name
			sc.res.ActionableAdvice = fmt.Sprintf("Stage %q rolled back (%s). Recorded for human decision; continue to stage %q.", stageCfg.Name, reason, sc.res.NextStage)
		} else {
			if finding.detected {
				sc.res.Decision = DecisionStopCircuitBreaker
			} else {
				sc.res.Decision = DecisionStopMaxRounds
			}
			sc.res.ActionableAdvice = fmt.Sprintf("Stage %q rolled back (%s). Pipeline stopped and report generated for human decision.", stageCfg.Name, reason)
			generateReport = true
		}
	} else {
		sc.res.Decision = DecisionRetry
		sc.res.ActionableAdvice = fmt.Sprintf("Fix errors in stage %q shown in error_tail, then call verify again.", stageCfg.Name)
	}

	if sc.st.BestFailureCount < 0 || sc.res.FailureCount < sc.st.BestFailureCount {
		sc.st.BestFailureCount = sc.res.FailureCount
	}
	sc.st.ErrorHashes = append(sc.st.ErrorHashes, sc.res.ErrorHash)
	sc.st.LastTouchedFiles = touchedFiles
	return generateReport, nil
}

func detectPatchLoop(st *state.StageState, cb config.CircuitBreakerConfig, errorHash string, failureCount int, touchedFiles []string) patchLoopFinding {
	if cb.StopOnSameError && slices.Contains(st.ErrorHashes, errorHash) {
		return patchLoopFinding{
			detected: true,
			reason:   "PATCH_LOOP_OSCILLATION (repeated error hash in stage history)",
		}
	}
	if cb.RollbackOnRegression && st.BestFailureCount >= 0 && failureCount > st.BestFailureCount {
		return patchLoopFinding{
			detected: true,
			reason:   fmt.Sprintf("PATCH_LOOP_REGRESSION (failures increased from %d to %d)", st.BestFailureCount, failureCount),
		}
	}
	if len(touchedFiles) > 0 && slices.Equal(st.LastTouchedFiles, touchedFiles) && st.BestFailureCount >= 0 && failureCount >= st.BestFailureCount {
		return patchLoopFinding{
			detected: true,
			reason:   fmt.Sprintf("PATCH_LOOP_SAME_FILES (repeated edits to %v without reducing failures)", touchedFiles),
		}
	}
	return patchLoopFinding{}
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
	if runCtx.Err() != nil {
		return buf.String(), runCtx.Err()
	}
	return buf.String(), err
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

func formatDiffStat(touchedFiles []string) string {
	if len(touchedFiles) == 0 {
		return "0 files changed"
	}
	return fmt.Sprintf("%d files changed: %s", len(touchedFiles), strings.Join(touchedFiles, ", "))
}
