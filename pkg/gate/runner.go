// Package gate runs deterministic multi-stage verification, patch-loop detection, and rollbacks.
package gate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"

	"github.com/artisticbones/workflows/internal/executil"
	"github.com/artisticbones/workflows/internal/runlog"
	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/report"
	"github.com/artisticbones/workflows/pkg/state"
)

// Sandbox defines the narrow set of Git worktree and history operations required by GateRunner.
// *sandbox.GitManager satisfies this interface.
type Sandbox interface {
	HeadCommit(ctx context.Context, worktreePath string) (string, error)
	GuardProtected(ctx context.Context, worktreePath string, patterns []string) ([]string, error)
	ChangedFiles(ctx context.Context, worktreePath, sinceCommit string) ([]string, error)
	Checkpoint(ctx context.Context, worktreePath, msg string) error
	RollbackToCommit(ctx context.Context, worktreePath, commit string) error
	FileHistory(ctx context.Context, worktreePath, baseCommit, file string) (bool, string)
}

// Decision is the deterministic verdict emitted by the gate runner.
type Decision string

const (
	// DecisionPass indicates all configured pipeline stages passed.
	DecisionPass Decision = state.DecisionPass
	// DecisionStagePassed indicates the current stage passed and the next stage is ready.
	DecisionStagePassed Decision = state.DecisionStagePassed
	// DecisionStageRolledBack indicates a non-blocking stage hit a patch-loop, rolled back, and advanced.
	DecisionStageRolledBack Decision = state.DecisionStageRolledBack
	// DecisionRetry indicates the current stage failed and another fix round is allowed.
	DecisionRetry Decision = state.DecisionRetry
	// DecisionStopCircuitBreaker indicates a patch-loop on a blocking stage halted the pipeline.
	DecisionStopCircuitBreaker Decision = state.DecisionStopCircuitBreaker
	// DecisionStopMaxRounds indicates the stage reached max_rounds and halted the pipeline.
	DecisionStopMaxRounds Decision = state.DecisionStopMaxRounds
)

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

func stageAccepted(stage config.StageConfig, status state.StageStatus) bool {
	return status == state.StagePassed || (stage.ContinueOnFail && status == state.StageRolledBack)
}

// VerifyResult holds the structured evidence for one verification round.
type VerifyResult struct {
	Stage            string             `json:"stage"`
	NextStage        string             `json:"next_stage,omitempty"`
	Round            int                `json:"round"`
	TaskRound        int                `json:"task_round"`
	CurrentPhase     string             `json:"current_phase"`
	BreakerState     state.BreakerState `json:"breaker_state"`
	Decision         Decision           `json:"decision"`
	Passed           bool               `json:"passed"`
	FailureCount     int                `json:"failure_count"`
	FailureKind      string             `json:"failure_kind,omitempty"`
	ErrorHash        string             `json:"error_hash"`
	ErrorTail        string             `json:"error_tail"`
	ViolatedFiles    []string           `json:"violated_files"`
	RestoredFiles    []string           `json:"restored_files,omitempty"`
	RolledBack       bool               `json:"rolled_back"`
	RollbackReason   string             `json:"rollback_reason,omitempty"`
	ReportFile       string             `json:"report_file,omitempty"`
	ActionableAdvice string             `json:"actionable_advice"`
}

type protectedOptionsGuard interface {
	GuardProtectedWithOptions(ctx context.Context, worktreePath string, patterns []string, protectNewFiles bool) ([]string, error)
}

// GateRunner executes deterministic multi-stage verification with patch-loop rollback.
type GateRunner struct {
	WorkDir string
	Config  *config.Config
	Sandbox Sandbox
	// AllowedWriteSet optionally restricts touched files to declared paths (used by DAG nodes).
	AllowedWriteSet []string
	// EmptyTestHint overrides the config field name suggested on [empty test run] failures.
	EmptyTestHint string
	// DeferReport lets the DAG worker publish a single report after saving its final breaker counters.
	DeferReport bool
}

// NewGateRunner constructs a GateRunner anchored at workDir.
func NewGateRunner(workDir string, cfg *config.Config, sb Sandbox) *GateRunner {
	if isNilSandbox(sb) {
		sb = nil
	}
	return &GateRunner{
		WorkDir: workDir,
		Config:  cfg,
		Sandbox: sb,
	}
}

func isNilSandbox(sb Sandbox) bool {
	if sb == nil {
		return true
	}
	v := reflect.ValueOf(sb)
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func:
		return v.IsNil()
	default:
		return false
	}
}

// Verify runs the current active stage in the configured pipeline.
func (r *GateRunner) Verify(ctx context.Context, taskName string) (*VerifyResult, error) {
	return r.VerifyStage(ctx, taskName, "")
}

// VerifyStage runs a specific stage (or the current active stage if stageName is empty).
func (r *GateRunner) VerifyStage(ctx context.Context, taskName, stageName string) (_ *VerifyResult, resultErr error) {
	ev, err := state.Load(r.WorkDir, taskName)
	if err != nil {
		return nil, fmt.Errorf("load state: %w", err)
	}

	stages, err := r.Config.Gates.ValidatedStages()
	if err != nil {
		return nil, err
	}

	stageIdx, stageCfg, err := selectStage(stages, ev.CurrentStageIndex, stageName)
	if err != nil {
		return nil, err
	}
	st := ev.Stage(stageCfg.Name)
	// Invalidate a past verdict before running checks that may fail or be interrupted.
	// When running or re-checking an earlier stage, also invalidate subsequent passed stages
	// so they must be re-verified on the new code before the pipeline can PASS.
	hasLaterPassed := false
	for i := stageIdx + 1; i < len(stages); i++ {
		if later := ev.Stages[stages[i].Name]; later != nil && later.Status == state.StagePassed {
			hasLaterPassed = true
			break
		}
	}
	rechecking := st.Status != state.StagePending || ev.VerifiedCommit != "" || hasLaterPassed
	if rechecking {
		st.Status = state.StagePending
		st.RollbackReason = ""
		ev.VerifiedCommit = ""
		for i := stageIdx + 1; i < len(stages); i++ {
			if later := ev.Stages[stages[i].Name]; later != nil && later.Status == state.StagePassed {
				later.Status = state.StagePending
				later.RollbackReason = ""
			}
		}
		if ev.CurrentStageIndex > stageIdx {
			ev.CurrentStageIndex = stageIdx
		}
		if err := state.Save(r.WorkDir, taskName, ev); err != nil {
			return nil, fmt.Errorf("invalidate previous verification: %w", err)
		}
	}
	logger := log.With(runlog.From(ctx), "task", taskName, "stage", stageCfg.Name, "round", st.Round+1)
	finish := runlog.Start(ctx, "gate evaluation", "task", taskName, "stage", stageCfg.Name, "round", st.Round+1)
	defer func() { finish(resultErr) }()
	gateStart := time.Now()

	tamperViolations, err := r.runTamperCheck(ctx, taskName)
	if err != nil {
		return nil, err
	}

	violated, touchedFiles, err := r.prepareSandboxState(ctx, ev, st)
	if err != nil {
		return nil, err
	}
	var restoredFiles []string
	if r.Sandbox != nil && len(violated) > 0 {
		restoredFiles = mergeUnique(restoredFiles, violated)
	}
	for _, tv := range tamperViolations {
		violated = mergeUnique(violated, []string{tv.File})
		if tv.Restored {
			restoredFiles = mergeUnique(restoredFiles, []string{tv.File})
		}
	}
	if len(violated) == 0 {
		if err := r.Config.Gates.ValidateRequiredDocs(r.WorkDir); err != nil {
			return nil, err
		}
	}

	ev.CurrentRound++
	st.Round++

	checkOutcome, err := r.runCheckPipeline(ctx, stageCheckRequest{
		taskName:         taskName,
		stageIdx:         stageIdx,
		stageCfg:         stageCfg,
		tamperViolations: tamperViolations,
		violatedFiles:    violated,
		touchedFiles:     touchedFiles,
		logger:           logger,
	})
	if err != nil {
		return nil, err
	}
	rawOut := checkOutcome.output
	passed := checkOutcome.passed
	failureKind := checkOutcome.failureKind

	res := &VerifyResult{
		Stage:         stageCfg.Name,
		Round:         st.Round,
		TaskRound:     ev.CurrentRound,
		Passed:        passed,
		FailureKind:   failureKind,
		ViolatedFiles: violated,
		RestoredFiles: restoredFiles,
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

	if !passed {
		res.ErrorTail = state.TailLines(rawOut, 80)
		res.FailureCount = countFailures(rawOut)
	}
	previous := ev.BreakerState
	if n := len(ev.History); n > 0 && ev.History[n-1].Stage != res.Stage {
		previous = nil
	}
	res.BreakerState = NewCircuitBreakerFromState(previous).Record(res.ErrorTail, len(violated) > 0, passed)
	var generateReport bool
	if passed {
		generateReport, err = r.handleStagePass(ctx, sc)
	} else {
		res.ErrorHash = res.BreakerState.LastErrorFingerprint
		generateReport, err = r.handleStageFail(ctx, sc)
	}
	if err != nil {
		return nil, err
	}

	ev.History = append(ev.History, state.RoundRecord{
		Stage:          stageCfg.Name,
		Round:          st.Round,
		Decision:       string(res.Decision),
		Passed:         res.Passed,
		FailureCount:   res.FailureCount,
		FailureKind:    res.FailureKind,
		ErrorHash:      res.ErrorHash,
		TouchedFiles:   touchedFiles,
		ViolatedFiles:  res.ViolatedFiles,
		RestoredFiles:  res.RestoredFiles,
		RolledBack:     res.RolledBack,
		GateDurationMS: time.Since(gateStart).Milliseconds(),
	})

	ev.RecordBreaker(res.BreakerState)
	res.CurrentPhase = res.Stage
	if res.NextStage != "" {
		res.CurrentPhase = res.NextStage
	}
	ev.CurrentPhase = res.CurrentPhase
	ev.PendingResume = nil
	logBreaker(runlog.From(ctx), taskName, res, res.BreakerState)
	if err := state.Save(r.WorkDir, taskName, ev); err != nil {
		return nil, fmt.Errorf("save state: %w", err)
	}

	penalized := len(res.ViolatedFiles) > 0 || res.RolledBack ||
		res.Decision == DecisionStopCircuitBreaker || res.Decision == DecisionStopMaxRounds
	if err := state.AppendTrajectory(r.WorkDir, state.TrajectoryEntry{
		TaskID:        taskName,
		Phase:         stageCfg.Name,
		Round:         st.Round,
		ErrorSig:      res.ErrorHash,
		ErrorTail:     state.TailLines(res.ErrorTail, 8),
		Reward:        state.ComputeReward(res.Passed, penalized),
		DiffStat:      formatTrajectoryDiffStat(touchedFiles, res.ViolatedFiles),
		FailureKind:   res.FailureKind,
		ViolatedFiles: slices.Clone(res.ViolatedFiles),
		RestoredFiles: slices.Clone(res.RestoredFiles),
	}); err != nil {
		return nil, fmt.Errorf("append trajectory: %w", err)
	}

	if (generateReport || rechecking) && !r.DeferReport {
		rep, repErr := report.Generate(ctx, r.WorkDir, taskName, r.Config, r.Sandbox)
		if repErr != nil {
			return nil, fmt.Errorf("generate report: %w", repErr)
		}
		res.ReportFile = rep.ReportFile
	}

	l := level.Info(logger)
	if !res.Passed || len(violated) > 0 {
		l = level.Warn(logger)
	}
	_ = l.Log("msg", "gate decision", "decision", res.Decision, "passed", res.Passed,
		"failure_kind", failureKind, "failures", res.FailureCount, "touched", len(touchedFiles),
		"violated", strings.Join(violated, ","), "rolled_back", res.RolledBack, "rollback_reason", res.RollbackReason)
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
	return checkProtected(ctx, r.WorkDir, baseline, r.Sandbox != nil)
}

type stageCheckRequest struct {
	taskName         string
	stageIdx         int
	stageCfg         config.StageConfig
	tamperViolations []TamperViolation
	violatedFiles    []string
	touchedFiles     []string
	logger           log.Logger
}

type stageCheckOutcome struct {
	handled     bool
	passed      bool
	failureKind string
	output      string
}

func (r *GateRunner) runCheckPipeline(ctx context.Context, req stageCheckRequest) (stageCheckOutcome, error) {
	checks := []func(context.Context, stageCheckRequest) (stageCheckOutcome, error){
		r.checkTamperStage,
		r.checkWriteSetStage,
		r.checkASTStage,
		r.checkCommandStage,
	}
	for _, check := range checks {
		outcome, err := check(ctx, req)
		if err != nil {
			return stageCheckOutcome{}, err
		}
		if outcome.handled {
			return outcome, nil
		}
	}
	return stageCheckOutcome{handled: true, passed: true}, nil
}

func (r *GateRunner) checkTamperStage(_ context.Context, req stageCheckRequest) (stageCheckOutcome, error) {
	if len(req.violatedFiles) == 0 {
		return stageCheckOutcome{}, nil
	}
	rawOut := formatTamperViolations(req.tamperViolations)
	if len(req.tamperViolations) == 0 {
		rawOut = "[tamper violation] protected files changed: " + strings.Join(req.violatedFiles, ", ")
	}
	return stageCheckOutcome{
		handled:     true,
		passed:      false,
		failureKind: state.FailureKindTamper,
		output:      rawOut,
	}, nil
}

func (r *GateRunner) checkWriteSetStage(_ context.Context, req stageCheckRequest) (stageCheckOutcome, error) {
	if len(r.AllowedWriteSet) == 0 || len(req.touchedFiles) == 0 {
		return stageCheckOutcome{}, nil
	}
	outOfScope := findOutOfWriteSetFiles(req.touchedFiles, r.AllowedWriteSet)
	if len(outOfScope) == 0 {
		return stageCheckOutcome{}, nil
	}
	_ = level.Warn(req.logger).Log("msg", "write_set check failed", "files", strings.Join(outOfScope, ","))
	return stageCheckOutcome{
		handled:     true,
		passed:      false,
		failureKind: state.FailureKindWriteSet,
		output: fmt.Sprintf("[write_set violation] modified files outside allowed write_set (%s): %s\n",
			strings.Join(r.AllowedWriteSet, ", "), strings.Join(outOfScope, ", ")),
	}, nil
}

func (r *GateRunner) checkASTStage(_ context.Context, req stageCheckRequest) (stageCheckOutcome, error) {
	if !r.shouldRunGoASTCheck(req.touchedFiles) {
		return stageCheckOutcome{}, nil
	}
	astViolations, astErr := r.runASTCheck(req.taskName, req.touchedFiles)
	if astErr != nil {
		return stageCheckOutcome{}, astErr
	}
	if len(astViolations) == 0 {
		return stageCheckOutcome{}, nil
	}
	first := astViolations[0]
	_ = level.Warn(req.logger).Log("msg", "AST check failed", "violations", len(astViolations),
		"kind", first.Kind, "file", first.File, "line", first.Line)
	return stageCheckOutcome{
		handled:     true,
		passed:      false,
		failureKind: state.FailureKindASTCheck,
		output:      formatASTViolations(astViolations),
	}, nil
}

func (r *GateRunner) checkCommandStage(ctx context.Context, req stageCheckRequest) (stageCheckOutcome, error) {
	_ = level.Info(req.logger).Log("msg", "running gate commands", "timeout", r.Config.Gates.Timeout())
	rawOut, passed := r.runStageCommands(ctx, req.stageIdx, req.stageCfg)
	failureKind := ""
	if !passed {
		failureKind = state.FailureKindCommand
		if strings.Contains(rawOut, "[empty test run]") {
			failureKind = state.FailureKindEmptyTests
		}
	}
	return stageCheckOutcome{
		handled:     true,
		passed:      passed,
		failureKind: failureKind,
		output:      rawOut,
	}, nil
}

func (r *GateRunner) shouldRunGoASTCheck(touchedFiles []string) bool {
	lang := strings.ToLower(strings.TrimSpace(r.Config.Language))
	if lang == "" || lang == "go" || lang == "generic" {
		return true
	}
	for _, f := range touchedFiles {
		if strings.HasSuffix(filepath.ToSlash(f), ".go") {
			return true
		}
	}
	return false
}

func findOutOfWriteSetFiles(touchedFiles, allowedWriteSet []string) []string {
	allowed := make([]string, 0, len(allowedWriteSet))
	for _, raw := range allowedWriteSet {
		if norm := normalizeScopePath(raw); norm != "" {
			allowed = append(allowed, norm)
		}
	}
	var violations []string
	for _, raw := range touchedFiles {
		norm := normalizeScopePath(raw)
		if norm == "" {
			continue
		}
		permitted := false
		for _, scope := range allowed {
			if scope == "." || norm == scope || strings.HasPrefix(norm, scope+"/") {
				permitted = true
				break
			}
		}
		if !permitted {
			violations = append(violations, norm)
		}
	}
	return violations
}

func normalizeScopePath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\\", "/")
	cleaned := path.Clean(s)
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "" {
		return "."
	}
	return cleaned
}

func (r *GateRunner) runASTCheck(taskName string, touchedFiles []string) ([]ASTViolation, error) {
	currentSigs, invalidPkgs, err := snapshotExportedSignaturesWithInvalid(r.WorkDir)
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
		violations = append(violations, compareSignatureBaselineFiltered(baselineSigs, currentSigs, invalidPkgs)...)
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
	if ev.CurrentRound == 0 && st.EntryCommit == "" {
		st.EntryCommit = ev.BaseCommit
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
		if r.Config.Gates.ProtectNewFiles {
			if optGuard, ok := r.Sandbox.(protectedOptionsGuard); ok {
				violated, err = optGuard.GuardProtectedWithOptions(ctx, r.WorkDir, protected, true)
			} else {
				violated, err = r.Sandbox.GuardProtected(ctx, r.WorkDir, protected)
			}
		} else {
			violated, err = r.Sandbox.GuardProtected(ctx, r.WorkDir, protected)
		}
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
				hint := strings.TrimSpace(r.EmptyTestHint)
				if hint == "" {
					hint = "allow_empty: true"
				}
				combined.WriteString("\n[empty test run] stage executed 0 tests (add tests or set " + hint + ")\n")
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
	sc.st.BestFailureCount = -1
	sc.st.LastErrorTail = ""

	if r.Sandbox != nil {
		if err := r.Sandbox.Checkpoint(ctx, r.WorkDir, fmt.Sprintf("loop: stage %s passed", stageCfg.Name)); err != nil {
			return false, fmt.Errorf("checkpoint stage %s: %w", stageCfg.Name, err)
		}
	}

	for i, stage := range sc.stages {
		if st := sc.ev.Stages[stage.Name]; st == nil || !stageAccepted(stage, st.Status) {
			sc.ev.CurrentStageIndex = i
			sc.res.Decision = DecisionStagePassed
			sc.res.NextStage = stage.Name
			sc.res.ActionableAdvice = fmt.Sprintf("Stage %q passed. Proceed to next stage %q.", stageCfg.Name, stage.Name)
			return false, nil
		}
	}
	if r.Sandbox != nil {
		head, err := r.Sandbox.HeadCommit(ctx, r.WorkDir)
		if err != nil {
			return false, err
		}
		sc.ev.VerifiedCommit = head
	}
	sc.ev.CurrentStageIndex = len(sc.stages)
	sc.res.Decision = DecisionPass
	sc.res.ActionableAdvice = "Pipeline complete. Review the stage results in the report."
	return true, nil
}

func (r *GateRunner) handleStageFail(ctx context.Context, sc *stageRunContext) (bool, error) {
	stage, st, res := sc.stageCfg(), sc.st, sc.res
	cb := r.Config.CircuitBreaker
	st.LastErrorTail = res.ErrorTail
	var reason string
	switch {
	case res.BreakerState.Tripped:
		// A hard stop takes precedence over optional stage advancement.
		res.Decision = DecisionStopCircuitBreaker
		if res.FailureKind == state.FailureKindTamper {
			detail, err := r.tamperSummary(stage.Name, res)
			if err != nil {
				return false, err
			}
			res.ActionableAdvice = res.BreakerState.Reason + ". " + detail + ". Do not modify, delete, or create files matching protected_regex/required_docs."
		} else {
			res.ActionableAdvice = res.BreakerState.Reason
		}
	case cb.StopOnSameError && slices.Contains(st.ErrorHashes, res.ErrorHash):
		reason = "PATCH_LOOP_OSCILLATION (repeated error hash in stage history)"
	case cb.RollbackOnRegression && st.BestFailureCount >= 0 && res.FailureCount > st.BestFailureCount:
		reason = fmt.Sprintf("PATCH_LOOP_REGRESSION (failures increased from %d to %d)", st.BestFailureCount, res.FailureCount)
	case st.Round >= cb.MaxRounds:
		reason = fmt.Sprintf("MAX_ROUNDS_EXCEEDED (%d/%d)", st.Round, cb.MaxRounds)
		res.Decision = DecisionStopMaxRounds
	default:
		res.Decision = DecisionRetry
		advice, err := r.retryAdvice(stage.Name, res)
		if err != nil {
			return false, err
		}
		res.ActionableAdvice = advice
	}

	if st.BestFailureCount < 0 || res.FailureCount < st.BestFailureCount {
		st.BestFailureCount = res.FailureCount
	}
	st.ErrorHashes = append(st.ErrorHashes, res.ErrorHash)
	if reason == "" {
		return res.Decision == DecisionStopCircuitBreaker, nil
	}
	if r.Sandbox != nil && st.EntryCommit != "" {
		if err := r.Sandbox.RollbackToCommit(ctx, r.WorkDir, st.EntryCommit); err != nil {
			return false, fmt.Errorf("rollback stage %s to %s: %w", stage.Name, st.EntryCommit, err)
		}
	}
	st.Status = state.StageRolledBack
	st.RollbackReason = reason
	res.RolledBack = true
	res.RollbackReason = reason
	tamperNote := ""
	if res.FailureKind == state.FailureKindTamper {
		detail, err := r.tamperSummary(stage.Name, res)
		if err != nil {
			return false, err
		}
		tamperNote = " " + detail + ". Do not modify, delete, or create files matching protected_regex/required_docs."
	}
	if stage.ContinueOnFail && sc.stageIdx+1 < len(sc.stages) && sc.explicitStage == "" {
		sc.ev.CurrentStageIndex = sc.stageIdx + 1
		res.Decision = DecisionStageRolledBack
		res.NextStage = sc.stages[sc.stageIdx+1].Name
		res.ActionableAdvice = fmt.Sprintf("Stage %q rolled back (%s).%s Continue to stage %q.", stage.Name, reason, tamperNote, res.NextStage)
		return false, nil
	}
	if res.Decision != DecisionStopMaxRounds {
		res.Decision = DecisionStopCircuitBreaker
		res.BreakerState.Tripped = true
		res.BreakerState.Status = BreakerStatusTripped
		res.BreakerState.Reason = reason
	}
	res.ActionableAdvice = fmt.Sprintf("Stage %q stopped (%s).%s Review the report.", stage.Name, reason, tamperNote)
	return true, nil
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
	executil.ConfigureTreeKill(cmd)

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

func (r *GateRunner) retryAdvice(stageName string, res *VerifyResult) (string, error) {
	if res.FailureKind != state.FailureKindTamper {
		return fmt.Sprintf("Fix errors in stage %q shown in error_tail, then call verify again.", stageName), nil
	}
	detail, err := r.tamperSummary(stageName, res)
	if err != nil {
		return "", err
	}
	return detail + ". Do not modify, delete, or create files matching protected_regex/required_docs; keep changes outside protected paths and call verify again.", nil
}

func (r *GateRunner) tamperSummary(stageName string, res *VerifyResult) (string, error) {
	files := strings.Join(res.ViolatedFiles, ", ")
	matchedRegex, err := matchProtectedPatterns(res.ViolatedFiles, r.Config.Gates.ProtectedRegex)
	if err != nil {
		return "", err
	}
	matchedDocs := matchRequiredDocs(res.ViolatedFiles, r.Config.Gates.RequiredDocs)
	var sb strings.Builder
	fmt.Fprintf(&sb, "Stage %q commands were not executed because protected file check triggered", stageName)
	if files != "" {
		fmt.Fprintf(&sb, " for [%s]", files)
	}
	var rules []string
	if len(matchedRegex) > 0 {
		rules = append(rules, "matched protected_regex: "+strings.Join(matchedRegex, ", "))
	}
	if len(matchedDocs) > 0 {
		rules = append(rules, "matched required_docs: "+strings.Join(matchedDocs, ", "))
	}
	if len(rules) > 0 {
		fmt.Fprintf(&sb, " (%s)", strings.Join(rules, "; "))
	}
	if len(res.RestoredFiles) > 0 {
		fmt.Fprintf(&sb, "; affected files were restored or removed (%s)", strings.Join(res.RestoredFiles, ", "))
	}
	return sb.String(), nil
}

func matchProtectedPatterns(files, patterns []string) ([]string, error) {
	active := make([]string, 0, len(patterns))
	for _, p := range patterns {
		if strings.TrimSpace(p) != "" && !slices.Contains(active, p) {
			active = append(active, p)
		}
	}
	compiled, err := compileProtectedPatterns(active)
	if err != nil {
		return nil, err
	}
	var matched []string
	for i, re := range compiled {
		for _, f := range files {
			if re.MatchString(filepath.ToSlash(f)) {
				matched = append(matched, active[i])
				break
			}
		}
	}
	return matched, nil
}

func matchRequiredDocs(files, docs []string) []string {
	var matched []string
	for _, raw := range docs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || filepath.IsAbs(trimmed) {
			continue
		}
		norm := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(trimmed)), "./")
		for _, f := range files {
			if filepath.ToSlash(f) == norm && !slices.Contains(matched, norm) {
				matched = append(matched, norm)
				break
			}
		}
	}
	return matched
}

func formatTrajectoryDiffStat(touchedFiles, violatedFiles []string) string {
	base := "0 files changed"
	if len(touchedFiles) > 0 {
		base = fmt.Sprintf("%d files changed: %s", len(touchedFiles), strings.Join(touchedFiles, ", "))
	}
	if len(violatedFiles) == 0 {
		return base
	}
	return fmt.Sprintf("%s; violated: %s", base, strings.Join(violatedFiles, ", "))
}
