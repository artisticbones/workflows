package audit

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/state"
)

// TrajectoryEntry is retained for callers of the original audit API.
//
// Deprecated: Use state.TrajectoryEntry instead.
type TrajectoryEntry = state.TrajectoryEntry

// Reward labels use the same values as persisted gate evidence.
//
// Deprecated: Use state.RewardPass, state.RewardFail, and state.RewardPenalty instead.
const (
	RewardPass    = state.RewardPass
	RewardFail    = state.RewardFail
	RewardPenalty = state.RewardPenalty
)

// ComputeReward returns the reward for one round.
//
// Deprecated: Use state.ComputeReward instead.
func ComputeReward(passed, penalized bool) float64 { return state.ComputeReward(passed, penalized) }

// TrajectoryPath returns the task's trajectory file.
//
// Deprecated: Use state.TrajectoryPath instead.
func TrajectoryPath(rootDir, taskID string) string { return state.TrajectoryPath(rootDir, taskID) }

// AppendTrajectory persists one round.
//
// Deprecated: Use state.AppendTrajectory instead.
func AppendTrajectory(rootDir string, entry TrajectoryEntry) error {
	return state.AppendTrajectory(rootDir, entry)
}

// LoadTrajectory returns the task's recorded rounds.
//
// Deprecated: Use state.LoadTrajectory instead.
func LoadTrajectory(rootDir, taskID string) ([]TrajectoryEntry, error) {
	return state.LoadTrajectory(rootDir, taskID)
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
	if rel, err := filepath.Rel(absRoot, absPath); err == nil && filepath.IsLocal(rel) {
		return filepath.ToSlash(rel)
	}
	if homeDir != "" {
		if rel, err := filepath.Rel(homeDir, absPath); err == nil && filepath.IsLocal(rel) {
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
