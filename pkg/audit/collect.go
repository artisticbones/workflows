package audit

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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
	Timestamp string  `json:"timestamp"`
	TaskID    string  `json:"task_id"`
	Phase     string  `json:"phase"`
	Round     int     `json:"round,omitempty"`
	ErrorSig  string  `json:"error_sig"`
	ErrorTail string  `json:"error_tail,omitempty"`
	Reward    float64 `json:"reward"`
	DiffStat  string  `json:"diff_stat"`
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

type doc struct {
	label   string
	content string
}

var vendorSkillSubdirs = [][]string{
	{".claude", "skills"},
	{".codex", "skills"},
	{".gemini", "skills"},
	{".agents", "skills"},
}

func collectDocs(rootDir string, opts Options) ([]doc, error) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("resolve root dir %s: %w", rootDir, err)
	}
	rootInfo, err := os.Stat(absRoot)
	if err != nil {
		return nil, fmt.Errorf("stat root dir %s: %w", rootDir, err)
	}
	if !rootInfo.IsDir() {
		return nil, fmt.Errorf("root dir %s is not a directory", rootDir)
	}

	docs := []doc{
		{
			label:   "<looper:session-guidelines>",
			content: config.SessionGuidelines,
		},
	}

	var filePaths []string
	filePaths = append(filePaths, config.ResolveAgentsFiles(absRoot)...)

	for _, extra := range opts.ExtraAgents {
		p := resolveRelative(absRoot, extra)
		info, statErr := os.Stat(p)
		if statErr != nil {
			return nil, fmt.Errorf("extra agent file %s: %w", extra, statErr)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("extra agent path %s is a directory, expected file", extra)
		}
		filePaths = append(filePaths, p)
	}

	fixedPaths := []string{
		filepath.Join(config.LoopDirName, "SPEC.md"),
		filepath.Join(config.LoopDirName, config.ConfigFileName),
	}
	cfg, cfgErr := config.LoadOptional(absRoot)
	if cfgErr != nil {
		return nil, fmt.Errorf("load config for audit docs: %w", cfgErr)
	}
	if cfg != nil {
		fixedPaths = append(fixedPaths, cfg.Gates.RequiredDocs...)
	}
	for _, rel := range fixedPaths {
		if strings.TrimSpace(rel) == "" {
			continue
		}
		p := resolveRelative(absRoot, rel)
		if info, statErr := os.Stat(p); statErr == nil && !info.IsDir() {
			filePaths = append(filePaths, p)
		} else if statErr != nil && !os.IsNotExist(statErr) {
			return nil, fmt.Errorf("stat %s: %w", p, statErr)
		}
	}

	homeDir, homeErr := os.UserHomeDir()
	skillBaseRoots := []string{absRoot}
	if opts.IncludeGlobalSkills {
		if homeErr != nil {
			return nil, fmt.Errorf("resolve home dir for global skills: %w", homeErr)
		}
		if homeDir != "" {
			skillBaseRoots = append(skillBaseRoots, homeDir)
		}
	} else if homeErr != nil {
		homeDir = ""
	}

	var autoSkillRoots []string
	for _, base := range skillBaseRoots {
		for _, sub := range vendorSkillSubdirs {
			parts := append([]string{base}, sub...)
			autoSkillRoots = append(autoSkillRoots, filepath.Join(parts...))
		}
	}

	for _, sr := range autoSkillRoots {
		found, walkErr := collectSkillsFromPath(sr, false)
		if walkErr != nil {
			return nil, walkErr
		}
		filePaths = append(filePaths, found...)
	}

	for _, extra := range opts.ExtraSkills {
		p := resolveRelative(absRoot, extra)
		found, walkErr := collectSkillsFromPath(p, true)
		if walkErr != nil {
			return nil, walkErr
		}
		filePaths = append(filePaths, found...)
	}

	uniquePaths, err := dedupAbsPaths(filePaths)
	if err != nil {
		return nil, err
	}

	for _, p := range uniquePaths {
		raw, readErr := os.ReadFile(p)
		if readErr != nil {
			return nil, fmt.Errorf("read %s: %w", p, readErr)
		}
		label := formatSourceLabel(absRoot, homeDir, p)
		docs = append(docs, doc{label: label, content: string(raw)})
	}
	return docs, nil
}

func collectSkillsFromPath(target string, required bool) ([]string, error) {
	info, err := os.Stat(target)
	if err != nil {
		if os.IsNotExist(err) && !required {
			return nil, nil
		}
		return nil, fmt.Errorf("stat skill path %s: %w", target, err)
	}
	if !info.IsDir() {
		return []string{target}, nil
	}

	var found []string
	if err := filepath.Walk(target, func(path string, fi os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !fi.IsDir() && strings.EqualFold(fi.Name(), "SKILL.md") {
			found = append(found, path)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("walk skills %s: %w", target, err)
	}
	return found, nil
}

func resolveRelative(absRoot, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(absRoot, p)
}

func formatSourceLabel(absRoot, homeDir, absPath string) string {
	if rel, err := filepath.Rel(absRoot, absPath); err == nil && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	if homeDir != "" {
		if rel, err := filepath.Rel(homeDir, absPath); err == nil && !strings.HasPrefix(rel, "..") {
			return "~/" + filepath.ToSlash(rel)
		}
	}
	return "<external>/" + filepath.ToSlash(filepath.Join(filepath.Base(filepath.Dir(absPath)), filepath.Base(absPath)))
}

func dedupAbsPaths(paths []string) ([]string, error) {
	caseInsensitive := runtime.GOOS == "windows" || runtime.GOOS == "darwin"
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		abs, err := filepath.Abs(p)
		if err != nil {
			return nil, fmt.Errorf("abs path %s: %w", p, err)
		}
		abs = filepath.Clean(abs)
		key := abs
		if caseInsensitive {
			key = strings.ToLower(abs)
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, abs)
	}
	return out, nil
}
