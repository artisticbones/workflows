package sandbox

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// Manager manages Git Worktree sandboxes and protected-file anti-cheat rollbacks.
type Manager interface {
	Create(ctx context.Context, taskName string) (worktreePath string, err error)
	Checkpoint(ctx context.Context, worktreePath, msg string) error
	RollbackToHead(ctx context.Context, worktreePath string) error
	GuardProtected(ctx context.Context, worktreePath string, patterns []string) ([]string, error)
	Cleanup(ctx context.Context, taskName string, merge, force bool) error
}

// GitManager implements Manager using git CLI commands.
type GitManager struct {
	RootDir string
}

// NewGitManager creates a GitManager anchored at rootDir.
func NewGitManager(rootDir string) *GitManager {
	return &GitManager{RootDir: rootDir}
}

// WorktreePath returns the sibling worktree path ../wt-<task>.
func (m *GitManager) WorktreePath(taskName string) string {
	return filepath.Join(filepath.Dir(m.RootDir), "wt-"+taskName)
}

// BranchName returns loop/<task>.
func BranchName(taskName string) string {
	return "loop/" + taskName
}

// Create initializes a git worktree at ../wt-<task> on branch loop/<task> and syncs .loop/.
func (m *GitManager) Create(ctx context.Context, taskName string) (string, error) {
	wtPath := m.WorktreePath(taskName)
	branch := BranchName(taskName)

	if _, err := runGit(ctx, m.RootDir, "worktree", "add", "-b", branch, wtPath, "HEAD"); err != nil {
		return "", fmt.Errorf("create worktree: %w", err)
	}

	srcLoop := filepath.Join(m.RootDir, ".loop")
	if info, err := os.Stat(srcLoop); err == nil && info.IsDir() {
		dstLoop := filepath.Join(wtPath, ".loop")
		if err := copyDir(srcLoop, dstLoop); err != nil {
			return "", fmt.Errorf("sync .loop to worktree: %w", err)
		}
	}

	if err := m.Checkpoint(ctx, wtPath, "loop: initial snapshot"); err != nil {
		return "", fmt.Errorf("initial checkpoint: %w", err)
	}
	return wtPath, nil
}

// Checkpoint commits all current changes in worktreePath while excluding .loop/state/.
func (m *GitManager) Checkpoint(ctx context.Context, worktreePath, msg string) error {
	if _, err := runGit(ctx, worktreePath, "add", "-A", "--", ".", ":(exclude).loop/state"); err != nil {
		return fmt.Errorf("git add: %w", err)
	}
	if _, err := runGit(ctx, worktreePath, "commit", "-m", msg, "--allow-empty"); err != nil {
		return fmt.Errorf("git commit: %w", err)
	}
	return nil
}

// RollbackToHead discards uncommitted changes in worktreePath.
func (m *GitManager) RollbackToHead(ctx context.Context, worktreePath string) error {
	if _, err := runGit(ctx, worktreePath, "reset", "--hard", "HEAD"); err != nil {
		return fmt.Errorf("git reset: %w", err)
	}
	return nil
}

// GuardProtected checks unstaged and staged git diffs and reverts any modified file matching patterns.
func (m *GitManager) GuardProtected(ctx context.Context, worktreePath string, patterns []string) ([]string, error) {
	compiled := make([]*regexp.Regexp, 0, len(patterns))
	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("compile protected regex %q: %w", p, err)
		}
		compiled = append(compiled, re)
	}

	unstagedOut, err := runGit(ctx, worktreePath, "diff", "--name-only")
	if err != nil {
		return nil, fmt.Errorf("git diff: %w", err)
	}
	stagedOut, err := runGit(ctx, worktreePath, "diff", "--cached", "--name-only")
	if err != nil {
		return nil, fmt.Errorf("git diff --cached: %w", err)
	}

	seen := make(map[string]struct{})
	var candidates []string
	for _, raw := range []string{unstagedOut, stagedOut} {
		for _, line := range strings.Split(raw, "\n") {
			file := strings.TrimSpace(line)
			if file == "" {
				continue
			}
			if _, ok := seen[file]; !ok {
				seen[file] = struct{}{}
				candidates = append(candidates, file)
			}
		}
	}

	var violated []string
	for _, file := range candidates {
		normalized := filepath.ToSlash(file)
		if matchesAny(normalized, compiled) {
			_, _ = runGit(ctx, worktreePath, "reset", "HEAD", "--", file)
			if _, err := runGit(ctx, worktreePath, "checkout", "--", file); err != nil {
				return violated, fmt.Errorf("revert protected file %s: %w", file, err)
			}
			violated = append(violated, file)
		}
	}
	return violated, nil
}

// Cleanup optionally merges loop/<task> into the current branch, removes the worktree, and deletes the branch.
func (m *GitManager) Cleanup(ctx context.Context, taskName string, merge, force bool) error {
	wtPath := m.WorktreePath(taskName)
	branch := BranchName(taskName)

	if merge {
		if _, err := runGit(ctx, m.RootDir, "merge", "--no-ff", branch, "-m", "Merge "+branch); err != nil {
			return fmt.Errorf("merge branch %s: %w", branch, err)
		}
	}

	if _, err := os.Stat(wtPath); err == nil {
		args := []string{"worktree", "remove"}
		if force {
			args = append(args, "--force")
		}
		args = append(args, wtPath)
		if _, err := runGit(ctx, m.RootDir, args...); err != nil {
			return fmt.Errorf("remove worktree: %w", err)
		}
	}
	_, _ = runGit(ctx, m.RootDir, "worktree", "prune")

	delFlag := "-d"
	if force {
		delFlag = "-D"
	}
	if _, err := runGit(ctx, m.RootDir, "branch", delFlag, branch); err != nil {
		return fmt.Errorf("delete branch %s: %w", branch, err)
	}
	return nil
}

func matchesAny(s string, patterns []*regexp.Regexp) bool {
	for _, re := range patterns {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return buf.String(), fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(buf.String()))
	}
	return buf.String(), nil
}

func copyDir(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode())
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode())
		if err != nil {
			return err
		}
		defer out.Close()
		_, err = io.Copy(out, in)
		return err
	})
}
