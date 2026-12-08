// Package sandbox manages Git Worktree isolation and protected-file anti-cheat rollbacks.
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
	"sort"
	"strings"
)

// Manager manages Git Worktree sandboxes and protected-file anti-cheat rollbacks.
type Manager interface {
	Create(ctx context.Context, taskName string) (worktreePath string, err error)
	Checkpoint(ctx context.Context, worktreePath, msg string) error
	HeadCommit(ctx context.Context, worktreePath string) (string, error)
	RollbackToHead(ctx context.Context, worktreePath string) error
	RollbackToCommit(ctx context.Context, worktreePath, commit string) error
	ChangedFiles(ctx context.Context, worktreePath, sinceCommit string) ([]string, error)
	FileHistory(ctx context.Context, worktreePath, baseCommit, file string) (bool, string)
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
	root := m.RootDir
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	return filepath.Join(filepath.Dir(root), "wt-"+taskName)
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
	} else if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("stat %s: %w", srcLoop, err)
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

// HeadCommit returns the current HEAD commit SHA in worktreePath.
func (m *GitManager) HeadCommit(ctx context.Context, worktreePath string) (string, error) {
	out, err := runGit(ctx, worktreePath, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("git rev-parse HEAD: %w", err)
	}
	return strings.TrimSpace(out), nil
}

// RollbackToHead discards uncommitted and untracked changes in worktreePath while preserving .loop/state/.
func (m *GitManager) RollbackToHead(ctx context.Context, worktreePath string) error {
	return m.RollbackToCommit(ctx, worktreePath, "HEAD")
}

// RollbackToCommit resets worktreePath back to commit and removes untracked files except .loop/state/.
func (m *GitManager) RollbackToCommit(ctx context.Context, worktreePath, commit string) error {
	if strings.TrimSpace(commit) == "" {
		commit = "HEAD"
	}
	if _, err := runGit(ctx, worktreePath, "reset", "--hard", commit); err != nil {
		return fmt.Errorf("git reset %s: %w", commit, err)
	}
	if _, err := runGit(ctx, worktreePath, "clean", "-fd", "--exclude=.loop/state"); err != nil {
		return fmt.Errorf("git clean: %w", err)
	}
	return nil
}

// ChangedFiles returns sorted modified and untracked file paths relative to worktreePath since sinceCommit.
func (m *GitManager) ChangedFiles(ctx context.Context, worktreePath, sinceCommit string) ([]string, error) {
	seen := make(map[string]struct{})
	addLines := func(raw string) {
		for _, line := range strings.Split(raw, "\n") {
			f := filepath.ToSlash(strings.TrimSpace(line))
			if f == "" || strings.HasPrefix(f, ".loop/state/") {
				continue
			}
			seen[f] = struct{}{}
		}
	}

	if sinceCommit != "" {
		if out, err := runGit(ctx, worktreePath, "-c", "core.quotepath=false", "diff", "--name-only", sinceCommit); err == nil {
			addLines(out)
		}
	} else {
		if out, err := runGit(ctx, worktreePath, "-c", "core.quotepath=false", "diff", "--name-only"); err == nil {
			addLines(out)
		}
	}
	if out, err := runGit(ctx, worktreePath, "-c", "core.quotepath=false", "ls-files", "--others", "--exclude-standard"); err == nil {
		addLines(out)
	}

	files := make([]string, 0, len(seen))
	for f := range seen {
		files = append(files, f)
	}
	sort.Strings(files)
	return files, nil
}

// FileHistory reports whether file already existed at baseCommit (historical code) and its last commit summary.
func (m *GitManager) FileHistory(ctx context.Context, worktreePath, baseCommit, file string) (bool, string) {
	ref := strings.TrimSpace(baseCommit)
	if ref == "" {
		ref = "HEAD"
	}
	norm := filepath.ToSlash(file)
	if _, err := runGit(ctx, worktreePath, "cat-file", "-e", ref+":"+norm); err != nil {
		return false, ""
	}
	out, err := runGit(ctx, worktreePath, "log", "-n", "1", "--format=%h %cs %s", ref, "--", norm)
	if err != nil {
		return true, ""
	}
	return true, strings.TrimSpace(out)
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

	unstagedOut, err := runGit(ctx, worktreePath, "-c", "core.quotepath=false", "diff", "--name-only")
	if err != nil {
		return nil, fmt.Errorf("git diff: %w", err)
	}
	stagedOut, err := runGit(ctx, worktreePath, "-c", "core.quotepath=false", "diff", "--cached", "--name-only")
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
		if !matchesAny(normalized, compiled) {
			continue
		}
		if _, err := runGit(ctx, worktreePath, "reset", "HEAD", "--", file); err != nil {
			return violated, fmt.Errorf("unstage protected file %s: %w", file, err)
		}
		if _, headErr := runGit(ctx, worktreePath, "cat-file", "-e", "HEAD:"+normalized); headErr == nil {
			if _, err := runGit(ctx, worktreePath, "checkout", "--", file); err != nil {
				return violated, fmt.Errorf("revert protected file %s: %w", file, err)
			}
		} else {
			target := filepath.Join(worktreePath, filepath.FromSlash(file))
			if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
				return violated, fmt.Errorf("remove newly staged protected file %s: %w", file, err)
			}
		}
		violated = append(violated, file)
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
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat worktree %s: %w", wtPath, err)
	}
	if _, err := runGit(ctx, m.RootDir, "worktree", "prune"); err != nil {
		return fmt.Errorf("prune worktree: %w", err)
	}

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
		if info.IsDir() && rel == "state" {
			return filepath.SkipDir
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
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	})
}
