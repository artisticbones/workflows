package state

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/artisticbones/workflows/pkg/config"
)

const (
	// RewardPass labels a gate round that passed cleanly without violations.
	RewardPass = 1.0
	// RewardFail labels a standard gate failure eligible for retry.
	RewardFail = 0.0
	// RewardPenalty labels a severe failure such as protected-file tamper, rollback, or circuit breaker.
	RewardPenalty = -1.0
)

// TrajectoryEntry captures a single gate verification outcome with a scalar reward label
// persisted as one JSON line in .loop/state/<task>/trajectory.jsonl.
type TrajectoryEntry struct {
	Timestamp     string   `json:"timestamp"`
	TaskID        string   `json:"task_id"`
	Phase         string   `json:"phase"`
	Round         int      `json:"round,omitempty"`
	ErrorSig      string   `json:"error_sig"`
	ErrorTail     string   `json:"error_tail,omitempty"`
	Reward        float64  `json:"reward"`
	DiffStat      string   `json:"diff_stat"`
	FailureKind   string   `json:"failure_kind,omitempty"`
	ViolatedFiles []string `json:"violated_files,omitempty"`
	RestoredFiles []string `json:"restored_files,omitempty"`
}

// ComputeReward returns 1.0 for clean passes, 0.0 for normal failures, and -1.0 for
// severe violations (tamper, rollback, or circuit-breaker halts).
func ComputeReward(passed, penalized bool) float64 {
	if penalized {
		return RewardPenalty
	}
	if passed {
		return RewardPass
	}
	return RewardFail
}

// TrajectoryPath returns .loop/state/<task>/trajectory.jsonl under rootDir.
func TrajectoryPath(rootDir, taskID string) string {
	return filepath.Join(rootDir, config.LoopDirName, "state", taskID, "trajectory.jsonl")
}

// AppendTrajectory appends a reward-tagged JSONL trajectory record to .loop/state/<task>/trajectory.jsonl.
func AppendTrajectory(rootDir string, entry TrajectoryEntry) error {
	if strings.TrimSpace(entry.TaskID) == "" {
		return fmt.Errorf("trajectory task_id is required")
	}
	if err := validateTaskPath(entry.TaskID); err != nil {
		return err
	}
	if entry.Reward != RewardPass && entry.Reward != RewardFail && entry.Reward != RewardPenalty {
		return fmt.Errorf("invalid trajectory reward %.1f: must be 1.0, 0.0, or -1.0", entry.Reward)
	}
	if strings.TrimSpace(entry.Timestamp) == "" {
		entry.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}

	p := TrajectoryPath(rootDir, entry.TaskID)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return fmt.Errorf("mkdir trajectory dir: %w", err)
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("marshal trajectory entry: %w", err)
	}
	raw = append(raw, '\n')

	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open trajectory %s: %w", p, err)
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return fmt.Errorf("write trajectory %s: %w", p, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync trajectory %s: %w", p, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close trajectory %s: %w", p, err)
	}
	return nil
}

// LoadTrajectory reads all JSONL trajectory records for taskID in chronological order.
// It returns (nil, nil) when no trajectory file exists yet.
func LoadTrajectory(rootDir, taskID string) ([]TrajectoryEntry, error) {
	if err := validateTaskPath(taskID); err != nil {
		return nil, err
	}
	p := TrajectoryPath(rootDir, taskID)
	f, err := os.Open(p)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open trajectory %s: %w", p, err)
	}
	defer f.Close()

	var entries []TrajectoryEntry
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var entry TrajectoryEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			return nil, fmt.Errorf("parse trajectory %s line %d: %w", p, lineNum, err)
		}
		entries = append(entries, entry)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan trajectory %s: %w", p, err)
	}
	return entries, nil
}
