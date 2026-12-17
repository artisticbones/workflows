package gate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/artisticbones/workflows/pkg/config"
)

const protectedHashesFileName = "protected_hashes.json"

// TamperViolation describes one protected file whose SHA-256 digest diverged from baseline.
type TamperViolation struct {
	File         string `json:"file"`
	ExpectedHash string `json:"expected_hash"`
	ActualHash   string `json:"actual_hash"`
	Restored     bool   `json:"restored"`
}

// ProtectedHashesPath returns .loop/state/<task>/protected_hashes.json under workDir.
func ProtectedHashesPath(workDir, taskName string) string {
	return filepath.Join(workDir, config.LoopDirName, "state", taskName, protectedHashesFileName)
}

// ComputeProtectedHashes walks workDir and computes SHA-256 hex digests for all files matching patterns.
func ComputeProtectedHashes(workDir string, patterns []string) (map[string]string, error) {
	compiled, err := compileProtectedPatterns(patterns)
	if err != nil {
		return nil, err
	}
	if len(compiled) == 0 {
		return map[string]string{}, nil
	}

	hashes := make(map[string]string)
	statePrefix := config.LoopDirName + "/state"

	err = filepath.Walk(workDir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(workDir, path)
		if err != nil {
			return err
		}
		norm := filepath.ToSlash(rel)
		if info.IsDir() {
			if norm == ".git" || norm == statePrefix || norm == "node_modules" || norm == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if !matchesAnyRegex(norm, compiled) {
			return nil
		}
		sum, err := hashFileSHA256(path)
		if err != nil {
			return fmt.Errorf("hash protected file %s: %w", norm, err)
		}
		hashes[norm] = sum
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk workdir for protected hashes: %w", err)
	}
	return hashes, nil
}

// SaveProtectedHashes atomically writes the protected-file SHA-256 baseline for taskName.
func SaveProtectedHashes(workDir, taskName string, hashes map[string]string) error {
	return writeJSONAtomic(ProtectedHashesPath(workDir, taskName), hashes)
}

// LoadProtectedHashes reads the protected-file SHA-256 baseline for taskName, returning (nil, nil) if absent.
func LoadProtectedHashes(workDir, taskName string) (map[string]string, error) {
	p := ProtectedHashesPath(workDir, taskName)
	raw, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read protected hashes %s: %w", p, err)
	}
	var hashes map[string]string
	if err := json.Unmarshal(raw, &hashes); err != nil {
		return nil, fmt.Errorf("parse protected hashes %s: %w", p, err)
	}
	return hashes, nil
}

// VerifyAndRestoreProtected verifies every baseline file's SHA-256 digest and automatically restores
// any modified or deleted file via git checkout -- <file> when inside a Git repository.
func VerifyAndRestoreProtected(ctx context.Context, workDir string, baseline map[string]string) ([]TamperViolation, error) {
	if len(baseline) == 0 {
		return nil, nil
	}

	files := make([]string, 0, len(baseline))
	for f := range baseline {
		files = append(files, f)
	}
	sort.Strings(files)

	inGit := isGitRepo(ctx, workDir) && hasGitHead(ctx, workDir)
	var violations []TamperViolation

	for _, rel := range files {
		expected := baseline[rel]
		fullPath := filepath.Join(workDir, filepath.FromSlash(rel))

		actual, err := hashFileSHA256(fullPath)
		if err == nil && actual == expected {
			continue
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return violations, fmt.Errorf("hash protected file %s: %w", rel, err)
		}
		if errors.Is(err, os.ErrNotExist) {
			actual = "<missing>"
		}

		v := TamperViolation{
			File:         rel,
			ExpectedHash: expected,
			ActualHash:   actual,
		}
		if inGit {
			if restoreErr := restoreFileWithGit(ctx, workDir, rel); restoreErr != nil {
				return violations, fmt.Errorf("restore tampered file %s: %w", rel, restoreErr)
			}
			v.Restored = true
		}
		violations = append(violations, v)
	}
	return violations, nil
}

func restoreFileWithGit(ctx context.Context, workDir, relPath string) error {
	// Unstage first in case the tampered file was staged in the index.
	_ = runGitQuiet(ctx, workDir, "reset", "HEAD", "--", relPath)
	if err := runGitQuiet(ctx, workDir, "checkout", "--", relPath); err != nil {
		return fmt.Errorf("git checkout -- %s: %w", relPath, err)
	}
	return nil
}

func runGitQuiet(ctx context.Context, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func compileProtectedPatterns(patterns []string) ([]*regexp.Regexp, error) {
	compiled := make([]*regexp.Regexp, 0, len(patterns))
	for _, p := range patterns {
		if strings.TrimSpace(p) == "" {
			continue
		}
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("compile protected regex %q: %w", p, err)
		}
		compiled = append(compiled, re)
	}
	return compiled, nil
}

func matchesAnyRegex(s string, patterns []*regexp.Regexp) bool {
	for _, re := range patterns {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

func hashFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeJSONAtomic(path string, v any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s: %w", path, err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file %s: %w", tmpPath, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename %s to %s: %w", tmpPath, path, err)
	}
	cleanup = false
	return nil
}

func formatTamperViolations(violations []TamperViolation) string {
	var sb strings.Builder
	sb.WriteString("[tamper violation] protected files modified against SHA-256 baseline:\n")
	for _, v := range violations {
		status := "not restored (non-git workspace)"
		if v.Restored {
			status = "auto-restored via git checkout"
		}
		fmt.Fprintf(&sb, "- %s (%s; expected=%s actual=%s)\n", v.File, status, v.ExpectedHash, v.ActualHash)
	}
	return sb.String()
}
