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

// ValidateTaskName keeps task, worktree, branch, and evidence paths valid and local.
func ValidateTaskName(task string) error {
	if !filepath.IsLocal(task) || task == "." || filepath.ToSlash(filepath.Clean(task)) != task || strings.ContainsAny(task, "\\:\n\r\t \x00~^?*[]@{}") {
		return fmt.Errorf("invalid task name %q", task)
	}
	if strings.Contains(task, "..") {
		return fmt.Errorf("invalid task name %q", task)
	}
	for _, seg := range strings.Split(task, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, ".lock") {
			return fmt.Errorf("invalid task name %q", task)
		}
	}
	for _, r := range task {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("invalid task name %q", task)
		}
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
func (m *GitManager) preparePath(ctx context.Context, path string, allowEmptyDir bool) error {
	if info, err := os.Lstat(path); err == nil {
		if !allowEmptyDir || !info.IsDir() {
			return fmt.Errorf("worktree path already exists: %s", path)
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		if len(entries) != 0 {
			return fmt.Errorf("preserving non-empty worktree directory %s", path)
		}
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
	return excludeDir(ctx, root, rel)
}

func excludeDir(ctx context.Context, root, rel string) error {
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

// prepareDAGRetry returns whether an existing branch is safe to reset. Never
// prune unrelated registrations or force-remove files from a previous attempt.
func (m *GitManager) prepareDAGRetry(ctx context.Context, task, path string) (bool, error) {
	branch := BranchName(task)
	exists, err := m.branchExists(ctx, branch)
	if err != nil {
		return false, err
	}
	if exists {
		if err := m.checkDAGBranch(ctx, branch); err != nil {
			return false, err
		}
	}
	registered, err := m.registeredWorktree(ctx, task)
	if err != nil {
		return false, err
	}
	if registered == "" {
		// Git can reuse an empty directory. Leave everything else untouched.
		return exists, nil
	}
	info, err := os.Lstat(path)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	if info != nil && !info.IsDir() {
		return false, fmt.Errorf("refusing to replace non-directory DAG path %s", path)
	}
	// Git may expand Windows short paths. Compare parents even if the old
	// checkout was deleted and only its registration remains.
	if path != registered {
		want, err := os.Stat(filepath.Dir(path))
		if err != nil {
			return false, err
		}
		got, err := os.Stat(filepath.Dir(registered))
		if err != nil {
			return false, err
		}
		if !os.SameFile(want, got) || filepath.Base(path) != filepath.Base(registered) {
			return false, fmt.Errorf("refusing to replace DAG worktree at another path: %s", registered)
		}
	}
	if info != nil {
		if err := m.checkOwner(ctx, registered); err != nil {
			return false, err
		}
		status, err := runGit(ctx, registered, "status", "--porcelain", "--untracked-files=all", "--ignored", "--ignore-submodules=none")
		if err != nil {
			return false, err
		}
		if status != "" {
			return false, fmt.Errorf("preserving DAG worktree %s with local changes or ignored files", registered)
		}
	}
	if _, err := runGit(ctx, m.RootDir, "worktree", "remove", registered); err != nil {
		return false, fmt.Errorf("remove stale DAG worktree %s: %w", registered, err)
	}
	return exists, nil
}

// checkDAGBranch allows merged history or one empty Looper snapshot. A snapshot
// containing files synced from .loop may be the only copy of those changes.
func (m *GitManager) checkDAGBranch(ctx context.Context, branch string) error {
	ref := "refs/heads/" + branch
	out, err := runGit(ctx, m.RootDir, "log", "-2", "--format=%P%x00%s", "HEAD.."+ref, "--")
	if err != nil {
		return err
	}
	if out == "" {
		return nil
	}
	parent, subject, ok := strings.Cut(strings.TrimSuffix(out, "\n"), "\x00")
	if ok && parent != "" && !strings.Contains(parent, " ") && subject == initialSnapshot {
		if _, err := runGit(ctx, m.RootDir, "diff", "--quiet", "--ignore-submodules=none", parent, ref, "--"); err == nil {
			return nil
		}
	}
	return fmt.Errorf("preserving DAG branch %s with unmerged commits", branch)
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
	dir, err := m.registeredWorktree(ctx, task)
	if err != nil || dir == "" {
		return "", err
	}
	if err := m.checkOwner(ctx, dir); err != nil {
		return "", err
	}
	return dir, nil
}

// registeredWorktree looks up the Git registration even if the directory is gone.
func (m *GitManager) registeredWorktree(ctx context.Context, task string) (string, error) {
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
