// Package report generates deterministic task completion and human-decision reports.
package report

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/state"
)

// FileHistoryProvider looks up whether a file existed prior to a task's base commit.
// *sandbox.GitManager satisfies this interface.
type FileHistoryProvider interface {
	FileHistory(ctx context.Context, worktreePath, baseCommit, file string) (bool, string)
}

// StageDisplayStatus is the final delivery status rendered in reports without mutating runtime state.StageStatus.
type StageDisplayStatus string

const (
	// StageDisplayPending indicates the stage is still in progress without a terminal outcome.
	StageDisplayPending StageDisplayStatus = StageDisplayStatus(state.StagePending)
	// StageDisplayPassed indicates the stage passed its deterministic gate.
	StageDisplayPassed StageDisplayStatus = StageDisplayStatus(state.StagePassed)
	// StageDisplayRolledBack indicates the stage rolled back and allowed pipeline continuation.
	StageDisplayRolledBack StageDisplayStatus = StageDisplayStatus(state.StageRolledBack)
	// StageDisplayBlocked indicates the stage was halted by a circuit breaker.
	StageDisplayBlocked StageDisplayStatus = "blocked"
	// StageDisplayFailed indicates the stage terminated in failure (agent failure, gate failure, timeout, or cancel).
	StageDisplayFailed StageDisplayStatus = "failed"
)

// StageSummary records the final outcome of one verification stage.
type StageSummary struct {
	Name           string             `json:"name"`
	Status         StageDisplayStatus `json:"status"`
	Rounds         int                `json:"rounds"`
	RollbackReason string             `json:"rollback_reason,omitempty"`
}

// HistoricalFileRef identifies a pre-existing file involved in a blocked stage.
type HistoricalFileRef struct {
	Path       string `json:"path"`
	LastCommit string `json:"last_commit,omitempty"`
}

// HumanDecisionItem captures factual context for a blocked, failed, or rolled-back stage requiring human decision.
// By design, it contains zero suggested solutions.
type HumanDecisionItem struct {
	Stage           string              `json:"stage"`
	Feature         string              `json:"feature"`
	Reason          string              `json:"reason"`
	LastDecision    string              `json:"last_decision,omitempty"`
	FailureKind     string              `json:"failure_kind,omitempty"`
	ViolatedFiles   []string            `json:"violated_files,omitempty"`
	RestoredFiles   []string            `json:"restored_files,omitempty"`
	BreakerState    *state.BreakerState `json:"breaker_state,omitempty"`
	InvolvesHistory bool                `json:"involves_history"`
	HistoricalFiles []HistoricalFileRef `json:"historical_files,omitempty"`
	NewFiles        []string            `json:"new_files,omitempty"`
	ErrorSummary    string              `json:"error_summary"`
}

// Report is the deterministic delivery summary written to .loop/state/<task>/REPORT.md.
type Report struct {
	TaskName       string              `json:"task_name"`
	CompletionRate int                 `json:"completion_rate"`
	PassedStages   int                 `json:"passed_stages"`
	TotalStages    int                 `json:"total_stages"`
	Stages         []StageSummary      `json:"stages"`
	Decisions      []HumanDecisionItem `json:"decisions"`
	Pitfalls       []PitfallRule       `json:"pitfalls,omitempty"`
	ReportFile     string              `json:"report_file"`
	Execution      *state.Execution    `json:"execution,omitempty"`
	Breaker        *state.BreakerState `json:"breaker_state,omitempty"`
	History        []state.RoundRecord `json:"history,omitempty"`
}

// Generate builds the deterministic report from evidence.json, .loop/SPEC.md, and Git history,
// and writes .loop/state/<task>/REPORT.md.
func Generate(ctx context.Context, workDir, taskName string, cfg *config.Config, sb FileHistoryProvider) (*Report, error) {
	if _, statErr := os.Stat(state.EvidencePath(workDir, taskName)); os.IsNotExist(statErr) {
		return nil, fmt.Errorf("no execution evidence found for task %q; run `looper run %s` first", taskName, taskName)
	} else if statErr != nil {
		return nil, fmt.Errorf("stat evidence for report: %w", statErr)
	}

	ev, err := state.Load(workDir, taskName)
	if err != nil {
		return nil, fmt.Errorf("load evidence for report: %w", err)
	}

	stages := cfg.Gates.EffectiveStages()
	stageNames := make([]string, 0, len(stages))
	stageCfgs := make(map[string]config.StageConfig, len(stages))
	for _, sc := range stages {
		stageNames = append(stageNames, sc.Name)
		stageCfgs[sc.Name] = sc
	}
	specContext := extractSpecFeature(workDir)

	if isNilHistoryProvider(sb) {
		sb = nil
	}
	rep := &Report{
		TaskName:   taskName,
		ReportFile: state.ReportPath(workDir, taskName),
	}
	applyFinalReportState(deriveContext{
		ctx:         ctx,
		ev:          ev,
		stageNames:  stageNames,
		stageCfgs:   stageCfgs,
		specContext: specContext,
		workDir:     workDir,
		history:     sb,
	}, rep)

	entries, trajErr := state.LoadTrajectory(workDir, taskName)
	if trajErr != nil {
		return nil, fmt.Errorf("load trajectory for report: %w", trajErr)
	}
	rep.Pitfalls = DistillPitfalls(entries)

	md := RenderMarkdown(rep)
	if err := os.MkdirAll(filepath.Dir(rep.ReportFile), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir report dir: %w", err)
	}
	if err := os.WriteFile(rep.ReportFile, []byte(md), 0o644); err != nil {
		return nil, fmt.Errorf("write report %s: %w", rep.ReportFile, err)
	}
	snapshot := *rep
	snapshot.ReportFile = filepath.Base(rep.ReportFile)
	if err := state.SaveJSON(filepath.Join(filepath.Dir(rep.ReportFile), "report.json"), &snapshot); err != nil {
		return nil, fmt.Errorf("save structured report: %w", err)
	}
	return rep, nil
}

// LoadArchive returns a historical report without re-evaluating the project's current gates,
// applying the same final status and human-decision derivation rules as Generate.
func LoadArchive(dir string) (*Report, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "report.json"))
	if os.IsNotExist(err) {
		return nil, fmt.Errorf("latest run has no generated report (evidence in %s)", dir)
	}
	if err != nil {
		return nil, fmt.Errorf("load archived report in %s: %w", dir, err)
	}
	var rep Report
	if err := json.Unmarshal(raw, &rep); err != nil {
		return nil, fmt.Errorf("decode archived report in %s: %w", dir, err)
	}

	ev, hasEvidence, err := loadArchivedEvidence(dir, &rep)
	if err != nil {
		return nil, err
	}

	stageNames := make([]string, 0, len(rep.Stages))
	var prevStages map[string]StageSummary
	if !hasEvidence {
		prevStages = make(map[string]StageSummary, len(rep.Stages))
	}
	for _, st := range rep.Stages {
		stageNames = append(stageNames, st.Name)
		if prevStages != nil {
			prevStages[st.Name] = st
		}
	}
	if len(stageNames) == 0 && ev != nil {
		stageNames = sortedStageNames(ev.Stages)
	}

	prevDecisions := make(map[string]HumanDecisionItem, len(rep.Decisions))
	for _, d := range rep.Decisions {
		prevDecisions[d.Stage] = d
	}

	specContext := "未提供 .loop/SPEC.md"
	for _, d := range rep.Decisions {
		if strings.TrimSpace(d.Feature) != "" {
			specContext = d.Feature
			break
		}
	}

	applyFinalReportState(deriveContext{
		ctx:           context.Background(),
		ev:            ev,
		stageNames:    stageNames,
		prevStages:    prevStages,
		prevDecisions: prevDecisions,
		specContext:   specContext,
	}, &rep)
	rep.ReportFile = filepath.Join(dir, "REPORT.md")
	return &rep, nil
}

func loadArchivedEvidence(dir string, rep *Report) (*state.Evidence, bool, error) {
	p := filepath.Join(dir, "evidence.json")
	raw, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		ev := &state.Evidence{
			TaskName:     rep.TaskName,
			Execution:    rep.Execution,
			BreakerState: rep.Breaker,
			History:      rep.History,
			Stages:       make(map[string]*state.StageState, len(rep.Stages)),
		}
		for _, st := range rep.Stages {
			rawStatus := state.StagePending
			switch st.Status {
			case StageDisplayPassed:
				rawStatus = state.StagePassed
			case StageDisplayRolledBack:
				rawStatus = state.StageRolledBack
			}
			ev.Stages[st.Name] = &state.StageState{
				Name:           st.Name,
				Status:         rawStatus,
				Round:          st.Rounds,
				RollbackReason: st.RollbackReason,
			}
		}
		return ev, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read archived evidence in %s: %w", dir, err)
	}
	var ev state.Evidence
	if err := json.Unmarshal(raw, &ev); err != nil {
		return nil, false, fmt.Errorf("decode archived evidence in %s: %w", dir, err)
	}
	if ev.Stages == nil {
		ev.Stages = make(map[string]*state.StageState)
	}
	return &ev, true, nil
}
