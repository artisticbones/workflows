// Package state persists cross-round and multi-stage verification evidence in .loop/state/<task>/.
package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// StageStatus represents the outcome of a verification stage.
type StageStatus string

const (
	// StagePending indicates the stage has not completed yet.
	StagePending StageStatus = "pending"
	// StagePassed indicates the stage passed its deterministic gate.
	StagePassed StageStatus = "passed"
	// StageRolledBack indicates the stage hit a patch-loop or limit and was rolled back.
	StageRolledBack StageStatus = "rolled_back"
)

// RoundRecord captures the deterministic evidence of a single verification round.
type RoundRecord struct {
	Stage         string   `json:"stage,omitempty"`
	Round         int      `json:"round"`
	Decision      string   `json:"decision"`
	Passed        bool     `json:"passed"`
	FailureCount  int      `json:"failure_count"`
	ErrorHash     string   `json:"error_hash"`
	TouchedFiles  []string `json:"touched_files,omitempty"`
	ViolatedFiles []string `json:"violated_files,omitempty"`
	RolledBack    bool     `json:"rolled_back,omitempty"`
}

// StageState tracks verification progress, patch-loop history, and rollback context for one stage.
type StageState struct {
	Name             string      `json:"name"`
	Status           StageStatus `json:"status"`
	EntryCommit      string      `json:"entry_commit,omitempty"`
	Round            int         `json:"round"`
	BestFailureCount int         `json:"best_failure_count"`
	ErrorHashes      []string    `json:"error_hashes,omitempty"`
	LastTouchedFiles []string    `json:"last_touched_files,omitempty"`
	AllTouchedFiles  []string    `json:"all_touched_files,omitempty"`
	RollbackReason   string      `json:"rollback_reason,omitempty"`
	LastErrorTail    string      `json:"last_error_tail,omitempty"`
}

// Evidence stores cross-round and multi-stage verification state for a task.
type Evidence struct {
	TaskName          string                 `json:"task_name"`
	BaseCommit        string                 `json:"base_commit,omitempty"`
	CurrentStageIndex int                    `json:"current_stage_index"`
	CurrentRound      int                    `json:"current_round"`
	BestFailureCount  int                    `json:"best_failure_count"`
	LastErrorHash     string                 `json:"last_error_hash"`
	Stages            map[string]*StageState `json:"stages,omitempty"`
	History           []RoundRecord          `json:"history"`
}

// Stage returns or initializes the StageState for stageName.
func (e *Evidence) Stage(stageName string) *StageState {
	if e.Stages == nil {
		e.Stages = make(map[string]*StageState)
	}
	st, ok := e.Stages[stageName]
	if !ok {
		st = &StageState{
			Name:             stageName,
			Status:           StagePending,
			BestFailureCount: -1,
		}
		e.Stages[stageName] = st
	}
	return st
}

// EvidencePath returns .loop/state/<task>/evidence.json under rootDir.
func EvidencePath(rootDir, taskName string) string {
	return filepath.Join(rootDir, ".loop", "state", taskName, "evidence.json")
}

// PromptPath returns .loop/state/<task>/prompt_<round>.md under rootDir.
func PromptPath(rootDir, taskName string, round int) string {
	return filepath.Join(rootDir, ".loop", "state", taskName, fmt.Sprintf("prompt_%d.md", round))
}

// ReportPath returns .loop/state/<task>/REPORT.md under rootDir.
func ReportPath(rootDir, taskName string) string {
	return filepath.Join(rootDir, ".loop", "state", taskName, "REPORT.md")
}

// Load reads evidence for taskName or returns a fresh Evidence if none exists yet.
func Load(rootDir, taskName string) (*Evidence, error) {
	p := EvidencePath(rootDir, taskName)
	raw, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return &Evidence{
			TaskName:         taskName,
			BestFailureCount: -1,
			Stages:           make(map[string]*StageState),
		}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read evidence %s: %w", p, err)
	}
	var ev Evidence
	if err := json.Unmarshal(raw, &ev); err != nil {
		return nil, fmt.Errorf("parse evidence %s: %w", p, err)
	}
	if ev.Stages == nil {
		ev.Stages = make(map[string]*StageState)
	}
	return &ev, nil
}

// Save persists evidence to .loop/state/<task>/evidence.json.
func Save(rootDir, taskName string, ev *Evidence) error {
	p := EvidencePath(rootDir, taskName)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return fmt.Errorf("mkdir state dir: %w", err)
	}
	data, err := json.MarshalIndent(ev, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal evidence: %w", err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		return fmt.Errorf("write evidence %s: %w", p, err)
	}
	return nil
}

// MarkLastRolledBack flags the latest recorded round as rolled back in evidence.json.
func MarkLastRolledBack(rootDir, taskName string) error {
	ev, err := Load(rootDir, taskName)
	if err != nil {
		return err
	}
	if len(ev.History) == 0 {
		return nil
	}
	ev.History[len(ev.History)-1].RolledBack = true
	return Save(rootDir, taskName, ev)
}
