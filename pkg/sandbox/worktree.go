package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/artisticbones/workflows/pkg/config"
)

// ValidateTaskName keeps task and evidence paths relative to their parent.
func ValidateTaskName(task string) error {
	if !filepath.IsLocal(task) || task == "." || filepath.ToSlash(filepath.Clean(task)) != task || strings.ContainsAny(task, "\\:\n\r\x00") {
		return fmt.Errorf("invalid task name %q", task)
	}
	return nil
}

// WorktreePath computes a new task path. FindWorktree locates existing tasks.
func (m *GitManager) WorktreePath(task string) string {
	dir := m.WorktreeDir
	if dir == "" {
		dir = config.DefaultWorktreeDir
	}
	root, err := filepath.Abs(m.RootDir)
	if err != nil {
		root = m.RootDir
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(root, dir)
	}
	if filepath.Clean(dir) == filepath.Dir(root) {
		task = "wt-" + task
	}
	return filepath.Join(dir, task)
}

// preparePath excludes only the new task directory, never a shared parent.
func (m *GitManager) preparePath(ctx context.Context, path string) error {
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("worktree path already exists: %s", path)
	} else if !os.IsNotExist(err) {
		return err
	}
	root, err := filepath.Abs(m.RootDir)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) {
		return nil
	}
	rel = filepath.ToSlash(rel)
	if strings.HasPrefix(strings.ToLower(rel), ".git/") || strings.ContainsAny(rel, "\r\n") {
		return fmt.Errorf("invalid worktree path %q", rel)
	}
	// Keep a single stable rule for the dedicated default directory.
	if strings.HasPrefix(rel, config.DefaultWorktreeDir+"/") {
		rel = config.DefaultWorktreeDir
	}
	if _, err := runGit(ctx, root, "check-ignore", "-q", "--", rel+"/"); err == nil {
		return nil
	}
	file, err := runGit(ctx, root, "rev-parse", "--path-format=absolute", "--git-path", "info/exclude")
	if err != nil {
		return err
	}
	file = filepath.Clean(strings.TrimSpace(file))
	if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
		return err
	}
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	escape := strings.NewReplacer("\\", "\\\\", "*", "\\*", "?", "\\?", "[", "\\[")
	if _, err := fmt.Fprintf(f, "\n/%s/\n", escape.Replace(rel)); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// prepareExistingTask removes a prior DAG/task worktree and branch before a new
// worktree is created. This makes retries safe after an interrupted run left
// either Git metadata or the task directory behind.
func (m *GitManager) prepareExistingTask(ctx context.Context, taskName, wtPath string) error {
	if _, err := runGit(ctx, m.RootDir, "worktree", "prune"); err != nil {
		return fmt.Errorf("prune stale worktrees: %w", err)
	}

	branch := BranchName(taskName)
	registered, err := m.registeredWorktreeForBranch(ctx, branch)
	if err != nil {
		return err
	}
	if registered != "" {
		if err := m.checkOwner(ctx, registered); err != nil {
			if _, statErr := os.Stat(registered); !os.IsNotExist(statErr) {
				return fmt.Errorf("validate stale worktree %s: %w", registered, err)
			}
		} else if _, err := runGit(ctx, m.RootDir, "worktree", "remove", "--force", registered); err != nil {
			return fmt.Errorf("remove stale worktree %s: %w", registered, err)
		}
	}

	root, err := filepath.Abs(m.RootDir)
	if err != nil {
		return fmt.Errorf("resolve repository root: %w", err)
	}
	if filepath.Clean(wtPath) == filepath.Clean(root) {
		return fmt.Errorf("refusing to remove repository root as task worktree")
	}
	if _, err := os.Lstat(wtPath); err == nil {
		if err := os.RemoveAll(wtPath); err != nil {
			return fmt.Errorf("remove stale worktree directory %s: %w", wtPath, err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect stale worktree directory %s: %w", wtPath, err)
	}

	branchExists, err := m.branchExists(ctx, branch)
	if err != nil {
		return err
	}
	if branchExists {
		if _, err := runGit(ctx, m.RootDir, "branch", "-D", branch); err != nil {
			return fmt.Errorf("remove stale task branch %s: %w", branch, err)
		}
	}
	return nil
}

func (m *GitManager) registeredWorktreeForBranch(ctx context.Context, branch string) (string, error) {
	out, err := runGit(ctx, m.RootDir, "worktree", "list", "--porcelain")
	if err != nil {
		return "", fmt.Errorf("list worktrees: %w", err)
	}
	var currentPath string
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "worktree ") {
			currentPath = filepath.Clean(strings.TrimPrefix(line, "worktree "))
			continue
		}
		if line == "branch refs/heads/"+branch {
			return currentPath, nil
		}
	}
	return "", nil
}

func (m *GitManager) branchExists(ctx context.Context, branch string) (bool, error) {
	cmd := exec.CommandContext(ctx, "git", "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	cmd.Dir = m.RootDir
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return false, nil
		}
		return false, fmt.Errorf("check task branch %s: %w", branch, err)
	}
	return true, nil
}

// FindWorktree resolves a task from this repository's linked worktrees, even
// after a directory configuration change. An empty result means no active task.
func (m *GitManager) FindWorktree(ctx context.Context, task string) (string, error) {
	if err := ValidateTaskName(task); err != nil {
		return "", err
	}
	listing, err := runGit(ctx, m.RootDir, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return "", err
	}
	records := strings.Split(listing, "\x00\x00")
	for i, record := range records {
		fields := strings.Split(record, "\x00")
		for _, field := range fields {
			if field != "branch refs/heads/"+BranchName(task) {
				continue
			}
			dir := filepath.Clean(strings.TrimPrefix(fields[0], "worktree "))
			if i == 0 || !filepath.IsAbs(dir) || !(strings.HasSuffix(filepath.ToSlash(dir), "/"+task) || strings.HasSuffix(filepath.ToSlash(dir), "/wt-"+task)) {
				return "", fmt.Errorf("refusing unexpected task worktree %q", dir)
			}
			if err := m.checkOwner(ctx, dir); err != nil {
				return "", err
			}
			return dir, nil
		}
	}
	return "", nil
}

func (m *GitManager) checkOwner(ctx context.Context, dir string) error {
	root, err := os.Stat(m.RootDir)
	if err != nil {
		return err
	}
	target, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if os.SameFile(root, target) {
		return fmt.Errorf("refusing to target current project as its own task worktree")
	}
	// A stale registration can point to a replacement directory or repository.
	gitFile, err := os.Lstat(filepath.Join(dir, ".git"))
	if err != nil {
		return err
	}
	if !gitFile.Mode().IsRegular() {
		return fmt.Errorf("expected linked worktree at %s", dir)
	}
	common := func(path string) (os.FileInfo, error) {
		out, err := runGit(ctx, path, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			return nil, err
		}
		return os.Stat(strings.TrimSpace(out))
	}
	a, err := common(m.RootDir)
	if err != nil {
		return err
	}
	b, err := common(dir)
	if err != nil {
		return err
	}
	if !os.SameFile(a, b) {
		return fmt.Errorf("worktree %s belongs to another repository", dir)
	}
	return nil
}
