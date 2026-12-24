package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

var ruleSkillSubdirs = [][]string{
	{".claude", "skills"},
	{".codex", "skills"},
	{".gemini", "skills"},
	{".agents", "skills"},
}

// ComputeRuleSnapshot hashes active rule files (.loop/config.yaml, AGENTS.md/agent.md,
// and project-local SKILL.md files) under rootDir so evaluators can track rule changes across runs.
func ComputeRuleSnapshot(rootDir string) (string, map[string]string, error) {
	if strings.TrimSpace(rootDir) == "" {
		return "", nil, nil
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return "", nil, fmt.Errorf("resolve root dir %s: %w", rootDir, err)
	}

	var candidates []string
	cfgPath := ConfigPath(absRoot)
	if info, statErr := os.Stat(cfgPath); statErr == nil && !info.IsDir() {
		candidates = append(candidates, cfgPath)
	}
	candidates = append(candidates, ResolveAgentsFiles(absRoot)...)

	for _, sub := range ruleSkillSubdirs {
		parts := append([]string{absRoot}, sub...)
		sr := filepath.Join(parts...)
		info, statErr := os.Stat(sr)
		if statErr != nil || !info.IsDir() {
			continue
		}
		if walkErr := filepath.Walk(sr, func(p string, fi os.FileInfo, wErr error) error {
			if wErr != nil {
				return wErr
			}
			if !fi.IsDir() && strings.EqualFold(fi.Name(), "SKILL.md") {
				candidates = append(candidates, p)
			}
			return nil
		}); walkErr != nil {
			return "", nil, fmt.Errorf("walk skills %s: %w", sr, walkErr)
		}
	}

	if len(candidates) == 0 {
		return "", nil, nil
	}

	hashes := make(map[string]string, len(candidates))
	for _, p := range candidates {
		absP, absErr := filepath.Abs(p)
		if absErr != nil {
			return "", nil, absErr
		}
		rel, relErr := filepath.Rel(absRoot, absP)
		if relErr != nil {
			return "", nil, fmt.Errorf("relative rule path for %s: %w", absP, relErr)
		}
		key := filepath.ToSlash(rel)
		if _, dup := hashes[key]; dup {
			continue
		}
		raw, readErr := os.ReadFile(absP)
		if readErr != nil {
			return "", nil, fmt.Errorf("read rule file %s: %w", absP, readErr)
		}
		sum := sha256.Sum256(raw)
		hashes[key] = hex.EncodeToString(sum[:])
	}

	if len(hashes) == 0 {
		return "", nil, nil
	}

	keys := make([]string, 0, len(hashes))
	for k := range hashes {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	h := sha256.New()
	for _, k := range keys {
		_, _ = fmt.Fprintf(h, "%s=%s\n", k, hashes[k])
	}
	return hex.EncodeToString(h.Sum(nil)), hashes, nil
}
