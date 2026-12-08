package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// RoundRecord captures the deterministic evidence of a single verification round.
type RoundRecord struct {
	Round         int      `json:"round"`
	Decision      string   `json:"decision"`
	Passed        bool     `json:"passed"`
	FailureCount  int      `json:"failure_count"`
	ErrorHash     string   `json:"error_hash"`
	ViolatedFiles []string `json:"violated_files,omitempty"`
	RolledBack    bool     `json:"rolled_back,omitempty"`
}

// Evidence stores cross-round verification state for a task.
type Evidence struct {
	TaskName         string        `json:"task_name"`
	CurrentRound     int           `json:"current_round"`
	BestFailureCount int           `json:"best_failure_count"`
	LastErrorHash    string        `json:"last_error_hash"`
	History          []RoundRecord `json:"history"`
}

// EvidencePath returns .loop/state/<task>/evidence.json.
func EvidencePath(rootDir, taskName string) string {
	return filepath.Join(rootDir, ".loop", "state", taskName, "evidence.json")
}

// Load reads evidence for taskName or returns a fresh Evidence if none exists yet.
func Load(rootDir, taskName string) (*Evidence, error) {
	p := EvidencePath(rootDir, taskName)
	raw, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return &Evidence{
			TaskName:         taskName,
			BestFailureCount: -1,
		}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read evidence %s: %w", p, err)
	}
	var ev Evidence
	if err := json.Unmarshal(raw, &ev); err != nil {
		return nil, fmt.Errorf("parse evidence %s: %w", p, err)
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
