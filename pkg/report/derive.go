package report

import (
	"context"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/state"
)

type deriveContext struct {
	ctx           context.Context
	ev            *state.Evidence
	stageNames    []string
	stageCfgs     map[string]config.StageConfig
	prevStages    map[string]StageSummary
	prevDecisions map[string]HumanDecisionItem
	specContext   string
	workDir       string
	history       FileHistoryProvider
}

func isNilHistoryProvider(sb FileHistoryProvider) bool {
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

func applyFinalReportState(dctx deriveContext, rep *Report) {
	if dctx.ev == nil {
		dctx.ev = &state.Evidence{
			TaskName: rep.TaskName,
			Stages:   make(map[string]*state.StageState),
		}
	}
	ev := dctx.ev
	if rep.TaskName == "" {
		rep.TaskName = ev.TaskName
	}
	rep.Execution = ev.Execution
	rep.Breaker = ev.BreakerState
	rep.History = ev.History
	rep.TotalStages = len(dctx.stageNames)
	rep.PassedStages = 0
	rep.CompletionRate = 0
	rep.Stages = make([]StageSummary, 0, len(dctx.stageNames))
	rep.Decisions = make([]HumanDecisionItem, 0)

	for _, name := range dctx.stageNames {
		st := ev.Stages[name]
		var scPtr *config.StageConfig
		if sc, ok := dctx.stageCfgs[name]; ok {
			scCopy := sc
			scPtr = &scCopy
		}

		rounds := 0
		if st != nil {
			rounds = st.Round
		}
		if rounds == 0 {
			rounds = countStageRounds(ev.History, name, len(dctx.stageNames) == 1)
		}

		status, reason := resolveStageOutcome(name, st, scPtr, ev, len(dctx.stageNames))
		if dctx.prevStages != nil {
			if prevSt, ok := dctx.prevStages[name]; ok {
				if (status == StageDisplayPending && (prevSt.Status == StageDisplayBlocked || prevSt.Status == StageDisplayFailed)) ||
					(status == StageDisplayFailed && prevSt.Status == StageDisplayBlocked) {
					status = prevSt.Status
					if strings.TrimSpace(prevSt.RollbackReason) != "" {
						reason = prevSt.RollbackReason
					}
				}
			}
		}
		if status == StageDisplayPassed {
			rep.PassedStages++
		}
		rep.Stages = append(rep.Stages, StageSummary{
			Name:           name,
			Status:         status,
			Rounds:         rounds,
			RollbackReason: reason,
		})

		if needsHumanDecision(status) {
			rep.Decisions = append(rep.Decisions, dctx.buildDecisionItem(name, st, reason, len(dctx.stageNames) == 1))
		}
	}

	// If no stages were configured (0 / 0) yet execution terminated in failure or breaker tripped,
	// still record a factual human decision item.
	if len(dctx.stageNames) == 0 && (isTerminalFailureStatus(normalizedExecStatus(ev.Execution)) || isBreakerTripped(ev.BreakerState)) {
		stageName := ev.CurrentPhase
		if stageName == "" && ev.Execution != nil && ev.Execution.FailurePhase != "" {
			stageName = ev.Execution.FailurePhase
		}
		if stageName == "" {
			stageName = "execution"
		}
		reason := pickTerminationReason(nil, lastStageRound(ev.History, stageName, true), ev, true)
		if prev, ok := dctx.prevDecisions[stageName]; ok && strings.TrimSpace(prev.Reason) != "" && dctx.prevStages != nil {
			reason = prev.Reason
		}
		rep.Decisions = append(rep.Decisions, dctx.buildDecisionItem(stageName, nil, reason, true))
	}

	if rep.TotalStages > 0 {
		rep.CompletionRate = (rep.PassedStages * 100) / rep.TotalStages
	}
}

func resolveStageOutcome(
	stageName string,
	st *state.StageState,
	stageCfg *config.StageConfig,
	ev *state.Evidence,
	totalStages int,
) (StageDisplayStatus, string) {
	singleStage := totalStages == 1
	lastRound := lastStageRound(ev.History, stageName, singleStage)
	execStatus := normalizedExecStatus(ev.Execution)
	execTerminalFail := isTerminalFailureStatus(execStatus)
	breakerTripped := isBreakerTripped(ev.BreakerState)
	roundBreakerTripped := lastRound != nil && isBreakerTripped(lastRound.BreakerState)
	stageActive := isCurrentActiveStage(stageName, lastRound, ev, singleStage)

	// 1. Explicitly passed stage.
	if st != nil && st.Status == state.StagePassed {
		return StageDisplayPassed, ""
	}

	// 2. Explicitly rolled-back stage.
	if st != nil && st.Status == state.StageRolledBack {
		if stageCfg != nil && stageCfg.ContinueOnFail && (lastRound == nil || lastRound.Decision == state.DecisionStageRolledBack) {
			return StageDisplayRolledBack, st.RollbackReason
		}
		if lastRound != nil && lastRound.Decision == state.DecisionStopCircuitBreaker && (execTerminalFail || breakerTripped || roundBreakerTripped) {
			return StageDisplayBlocked, pickTerminationReason(st, lastRound, ev, stageActive)
		}
		if lastRound != nil && lastRound.Decision == state.DecisionStopMaxRounds {
			return StageDisplayFailed, pickTerminationReason(st, lastRound, ev, stageActive)
		}
		return StageDisplayRolledBack, st.RollbackReason
	}

	// 3. Circuit breaker halted the stage.
	if (lastRound != nil && (lastRound.Decision == state.DecisionStopCircuitBreaker || roundBreakerTripped)) || (breakerTripped && stageActive) {
		return StageDisplayBlocked, pickTerminationReason(st, lastRound, ev, stageActive)
	}

	// 4. Terminal failure: max rounds, agent failure, gate failure, timeout, or cancel.
	if lastRound != nil && lastRound.Decision == state.DecisionStopMaxRounds {
		return StageDisplayFailed, pickTerminationReason(st, lastRound, ev, stageActive)
	}
	if execTerminalFail && stageActive {
		return StageDisplayFailed, pickTerminationReason(st, lastRound, ev, stageActive)
	}
	if ev.PendingResume != nil && ev.PendingResume.Stage == stageName && strings.TrimSpace(ev.PendingResume.Reason) != "" {
		return StageDisplayFailed, ev.PendingResume.Reason
	}

	// 5. Still running with no terminal outcome.
	return StageDisplayPending, ""
}

func isCurrentActiveStage(stageName string, lastRound *state.RoundRecord, ev *state.Evidence, singleStage bool) bool {
	if singleStage {
		return true
	}
	if ev != nil && strings.TrimSpace(ev.CurrentPhase) != "" {
		return ev.CurrentPhase == stageName
	}
	if ev != nil {
		for i := len(ev.History) - 1; i >= 0; i-- {
			if st := strings.TrimSpace(ev.History[i].Stage); st != "" {
				return st == stageName
			}
		}
	}
	return lastRound != nil
}

func needsHumanDecision(status StageDisplayStatus) bool {
	return status == StageDisplayRolledBack || status == StageDisplayBlocked || status == StageDisplayFailed
}

func (dctx deriveContext) buildDecisionItem(
	stageName string,
	st *state.StageState,
	reason string,
	singleStage bool,
) HumanDecisionItem {
	ev := dctx.ev
	var prev *HumanDecisionItem
	if d, ok := dctx.prevDecisions[stageName]; ok {
		dCopy := d
		prev = &dCopy
	}

	lastRound := lastStageRound(ev.History, stageName, singleStage)
	stageActive := isCurrentActiveStage(stageName, lastRound, ev, singleStage)
	errTail := ""
	if st != nil {
		errTail = st.LastErrorTail
	}
	if errTail == "" && ev.PendingResume != nil && ev.PendingResume.Stage == stageName {
		errTail = ev.PendingResume.Reason
	}
	if errTail == "" && prev != nil {
		errTail = prev.ErrorSummary
	}

	violated, restored := collectStageProtectionFiles(ev.History, stageName, singleStage, errTail)
	if len(violated) == 0 && prev != nil && len(prev.ViolatedFiles) > 0 {
		violated = append([]string(nil), prev.ViolatedFiles...)
	}
	if len(restored) == 0 && prev != nil && len(prev.RestoredFiles) > 0 {
		restored = append([]string(nil), prev.RestoredFiles...)
	}

	lastDecision := ""
	failureKind := ""
	if lastRound != nil {
		lastDecision = lastRound.Decision
		failureKind = lastRound.FailureKind
	}
	if failureKind == "" && stageActive {
		execStatus := normalizedExecStatus(ev.Execution)
		switch execStatus {
		case state.ExecStatusTimeout, state.ExecStatusCanceled:
			failureKind = execStatus
		case state.ExecStatusFailed:
			if ev.Execution != nil && ev.Execution.FailurePhase != "" {
				failureKind = ev.Execution.FailurePhase
			} else {
				failureKind = state.ExecStatusFailed
			}
		}
	}
	if failureKind == "" && ev.PendingResume != nil && ev.PendingResume.Stage == stageName {
		failureKind = state.FailureKindAgent
	}
	if lastDecision == "" && prev != nil {
		lastDecision = prev.LastDecision
	}
	if failureKind == "" && prev != nil {
		failureKind = prev.FailureKind
	}

	var bsSrc *state.BreakerState
	switch {
	case lastRound != nil && isBreakerTripped(lastRound.BreakerState):
		bsSrc = lastRound.BreakerState
	case stageActive && isBreakerTripped(ev.BreakerState):
		bsSrc = ev.BreakerState
	case lastRound != nil && lastRound.BreakerState != nil:
		bsSrc = lastRound.BreakerState
	case stageActive && ev.BreakerState != nil:
		bsSrc = ev.BreakerState
	case prev != nil && prev.BreakerState != nil:
		bsSrc = prev.BreakerState
	}
	var bsCopy *state.BreakerState
	if bsSrc != nil {
		cp := *bsSrc
		if len(bsSrc.RecentFingerprints) > 0 {
			cp.RecentFingerprints = append([]string(nil), bsSrc.RecentFingerprints...)
		}
		bsCopy = &cp
	}

	feature := buildFeatureLabel(dctx.specContext, errTail)
	if prev != nil && strings.TrimSpace(prev.Feature) != "" && (dctx.workDir == "" || dctx.specContext == "未提供 .loop/SPEC.md") {
		feature = prev.Feature
	}

	item := HumanDecisionItem{
		Stage:         stageName,
		Feature:       feature,
		Reason:        reason,
		LastDecision:  lastDecision,
		FailureKind:   failureKind,
		ViolatedFiles: violated,
		RestoredFiles: restored,
		BreakerState:  bsCopy,
		ErrorSummary:  state.TailLines(errTail, 20),
	}

	if st != nil && len(st.AllTouchedFiles) > 0 && (dctx.history != nil || prev == nil) {
		for _, f := range st.AllTouchedFiles {
			if dctx.history != nil && dctx.workDir != "" {
				if isHist, lastCommit := dctx.history.FileHistory(dctx.ctx, dctx.workDir, ev.BaseCommit, f); isHist {
					item.InvolvesHistory = true
					item.HistoricalFiles = append(item.HistoricalFiles, HistoricalFileRef{
						Path:       f,
						LastCommit: lastCommit,
					})
					continue
				}
			}
			item.NewFiles = append(item.NewFiles, f)
		}
	} else if prev != nil {
		item.InvolvesHistory = prev.InvolvesHistory
		item.HistoricalFiles = append([]HistoricalFileRef(nil), prev.HistoricalFiles...)
		item.NewFiles = append([]string(nil), prev.NewFiles...)
	}
	return item
}

func pickTerminationReason(st *state.StageState, lastRound *state.RoundRecord, ev *state.Evidence, stageActive bool) string {
	if lastRound != nil && isBreakerTripped(lastRound.BreakerState) && strings.TrimSpace(lastRound.BreakerState.Reason) != "" {
		return lastRound.BreakerState.Reason
	}
	if stageActive && ev != nil && isBreakerTripped(ev.BreakerState) && strings.TrimSpace(ev.BreakerState.Reason) != "" {
		return ev.BreakerState.Reason
	}
	if st != nil && strings.TrimSpace(st.RollbackReason) != "" {
		return st.RollbackReason
	}
	if stageActive && ev != nil && ev.Execution != nil {
		status := normalizedExecStatus(ev.Execution)
		phase := strings.TrimSpace(ev.Execution.FailurePhase)
		switch status {
		case state.ExecStatusTimeout:
			if phase != "" {
				return fmt.Sprintf("execution timeout at phase %s", phase)
			}
			return "execution timeout"
		case state.ExecStatusCanceled:
			if phase != "" {
				return fmt.Sprintf("execution canceled at phase %s", phase)
			}
			return "execution canceled"
		case state.ExecStatusFailed:
			if lastRound != nil && lastRound.FailureKind != "" {
				if phase != "" {
					return fmt.Sprintf("%s failure at phase %s", lastRound.FailureKind, phase)
				}
				return fmt.Sprintf("%s failure", lastRound.FailureKind)
			}
			if phase != "" {
				return fmt.Sprintf("execution failed at phase %s", phase)
			}
			return "execution failed"
		}
	}
	if lastRound != nil {
		if lastRound.Decision != "" {
			if lastRound.FailureKind != "" {
				return fmt.Sprintf("%s (%s)", lastRound.Decision, lastRound.FailureKind)
			}
			return lastRound.Decision
		}
		if lastRound.FailureKind != "" {
			return fmt.Sprintf("%s failure", lastRound.FailureKind)
		}
	}
	if ev != nil && ev.PendingResume != nil && strings.TrimSpace(ev.PendingResume.Reason) != "" {
		return ev.PendingResume.Reason
	}
	return "stage failed"
}

func lastStageRound(history []state.RoundRecord, stageName string, singleStage bool) *state.RoundRecord {
	for i := len(history) - 1; i >= 0; i-- {
		r := history[i]
		if r.Stage == stageName || (r.Stage == "" && singleStage) {
			cp := r
			return &cp
		}
	}
	return nil
}

func countStageRounds(history []state.RoundRecord, stageName string, singleStage bool) int {
	n := 0
	for _, r := range history {
		if r.Stage == stageName || (r.Stage == "" && singleStage) {
			n++
		}
	}
	return n
}

var autoRestoredLineRe = regexp.MustCompile(`(?m)^-\s+(.+?)\s+\(auto-restored via git checkout;`)

func collectStageProtectionFiles(history []state.RoundRecord, stageName string, singleStage bool, errTail string) ([]string, []string) {
	var violated []string
	var restored []string
	appendUnique := func(dst []string, items []string) []string {
		for _, item := range items {
			item = strings.TrimSpace(item)
			if item == "" || slices.Contains(dst, item) {
				continue
			}
			dst = append(dst, item)
		}
		return dst
	}
	for _, r := range history {
		if r.Stage != stageName && !(r.Stage == "" && singleStage) {
			continue
		}
		violated = appendUnique(violated, r.ViolatedFiles)
		restored = appendUnique(restored, r.RestoredFiles)
	}
	if len(restored) == 0 && errTail != "" {
		for _, m := range autoRestoredLineRe.FindAllStringSubmatch(strings.ReplaceAll(errTail, "\r\n", "\n"), -1) {
			restored = appendUnique(restored, []string{m[1]})
		}
	}
	return violated, restored
}

func sortedStageNames(stages map[string]*state.StageState) []string {
	if len(stages) == 0 {
		return nil
	}
	names := make([]string, 0, len(stages))
	for name := range stages {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func normalizedExecStatus(exec *state.Execution) string {
	if exec == nil {
		return ""
	}
	s := strings.ToLower(strings.TrimSpace(exec.Status))
	if s == "cancelled" {
		return state.ExecStatusCanceled
	}
	return s
}

func isTerminalFailureStatus(status string) bool {
	return status == state.ExecStatusFailed || status == state.ExecStatusTimeout || status == state.ExecStatusCanceled
}

func isBreakerTripped(bs *state.BreakerState) bool {
	return bs != nil && (bs.Tripped || bs.Status == state.BreakerStatusTripped)
}

func allStagesPassed(rep *Report) bool {
	if rep == nil || rep.TotalStages <= 0 || len(rep.Stages) == 0 {
		return false
	}
	if rep.PassedStages != rep.TotalStages {
		return false
	}
	for _, st := range rep.Stages {
		if st.Status != StageDisplayPassed {
			return false
		}
	}
	if isTerminalFailureStatus(normalizedExecStatus(rep.Execution)) {
		return false
	}
	if isBreakerTripped(rep.Breaker) {
		return false
	}
	return true
}
