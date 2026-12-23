// Package sandbox manages Git Worktree isolation and protected-file anti-cheat rollbacks.
package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/go-kit/log/level"

	"github.com/artisticbones/workflows/internal/runlog"
	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/state"
)

// GitManager manages Git Worktree sandboxes and protected-file anti-cheat rollbacks using git CLI commands.
type GitManager struct {
	RootDir     string
	WorktreeDir string
}

// NewGitManager creates a GitManager anchored at rootDir.
func NewGitManager(rootDir string) *GitManager {
	return &GitManager{RootDir: rootDir}
}

// BranchName returns loop/<task>.
func BranchName(taskName string) string {
	return "loop/" + taskName
}

// CheckBaseBranch verifies the requested integration branch without switching the caller's checkout.
func (m *GitManager) CheckBaseBranch(ctx context.Context, base string) error {
	if base == "" {
		return nil
	}
	branch, err := runGit(ctx, m.RootDir, "branch", "--show-current")
	if err != nil {
		return err
	}
	if current := strings.TrimSpace(branch); current != base {
		return fmt.Errorf("blueprint base_branch %q does not match current branch %q", base, current)
	}
	return nil
}

const initialSnapshot = "loop: initial snapshot"

// Create initializes a new task without replacing an existing worktree or branch.
func (m *GitManager) Create(ctx context.Context, taskName string) (string, error) {
	return m.create(ctx, taskName, false)
}

// CreateDAG creates a node worktree, allowing safe retries only for DAG tasks.
func (m *GitManager) CreateDAG(ctx context.Context, taskName string) (string, error) {
	if !strings.HasPrefix(taskName, "dag-") || taskName == "dag-" || strings.Contains(taskName, "/") {
		return "", fmt.Errorf("invalid DAG task name %q", taskName)
	}
	return m.create(ctx, taskName, true)
}

func (m *GitManager) create(ctx context.Context, taskName string, dag bool) (string, error) {
	if err := ValidateTaskName(taskName); err != nil {
		return "", err
	}
	wtPath := m.WorktreePath(taskName)
	branchFlag := "-b"
	if dag {
		reset, err := m.prepareDAGRetry(ctx, taskName, wtPath)
		if err != nil {
			return "", err
		}
		if reset {
			branchFlag = "-B"
		}
	}
	if err := m.preparePath(ctx, wtPath, dag); err != nil {
		return "", err
	}
	branch := BranchName(taskName)

	if _, err := runGit(ctx, m.RootDir, "worktree", "add", branchFlag, branch, wtPath, "HEAD"); err != nil {
		return "", fmt.Errorf("create worktree: %w", err)
	}
	cleanupCreated := func(cause error) (string, error) {
		if !dag {
			return "", cause
		}
		return "", errors.Join(cause, m.Cleanup(context.WithoutCancel(ctx), taskName, false, true))
	}

	srcLoop := filepath.Join(m.RootDir, config.LoopDirName)
	if info, err := os.Stat(srcLoop); err == nil && info.IsDir() {
		dstLoop := filepath.Join(wtPath, config.LoopDirName)
		if err := copyDir(srcLoop, dstLoop); err != nil {
			return cleanupCreated(fmt.Errorf("sync .loop to worktree: %w", err))
		}
	} else if err != nil && !os.IsNotExist(err) {
		return cleanupCreated(fmt.Errorf("stat %s: %w", srcLoop, err))
	}

	if err := m.checkpoint(ctx, wtPath, initialSnapshot, true); err != nil {
		return cleanupCreated(fmt.Errorf("initial checkpoint: %w", err))
	}
	return wtPath, nil
}

// Checkpoint commits staged changes in worktreePath while excluding .loop/state/.
// When there are no changes relative to HEAD, it skips creating an empty commit.
func (m *GitManager) Checkpoint(ctx context.Context, worktreePath, msg string) error {
	return m.checkpoint(ctx, worktreePath, msg, false)
}

func (m *GitManager) checkpoint(ctx context.Context, worktreePath, msg string, allowEmpty bool) error {
	// A literal prefix naming an ignored directory makes git add fail, even
	// on an exclusion. Start with a wildcard so Git only filters matches.
	excludeArg := ":(exclude,glob)**/" + config.LoopDirName + "/state/**"
	if _, err := runGit(ctx, worktreePath, "add", "-A", "--", ".", excludeArg); err != nil {
		return fmt.Errorf("git add: %w", err)
	}
	if !allowEmpty {
		hasChanges, err := hasStagedChanges(ctx, worktreePath)
		if err != nil {
			return fmt.Errorf("check staged changes: %w", err)
		}
		if !hasChanges {
			return nil
		}
	}
	args := []string{"commit", "-m", msg}
	if allowEmpty {
		args = append(args, "--allow-empty")
	}
	if _, err := runGit(ctx, worktreePath, args...); err != nil {
		return fmt.Errorf("git commit: %w", err)
	}
	return nil
}

func hasStagedChanges(ctx context.Context, worktreePath string) (bool, error) {
	cmd := exec.CommandContext(ctx, "git", "diff", "--cached", "--quiet")
	cmd.Dir = worktreePath
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return true, nil
		}
		return false, fmt.Errorf("git diff --cached --quiet: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return false, nil
}

// HeadCommit returns the current HEAD commit SHA in worktreePath.
func (m *GitManager) HeadCommit(ctx context.Context, worktreePath string) (string, error) {
	out, err := runGit(ctx, worktreePath, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("git rev-parse HEAD: %w", err)
	}
	return strings.TrimSpace(out), nil
}

// RollbackToCommit resets worktreePath back to commit and removes untracked files except .loop/state/.
func (m *GitManager) RollbackToCommit(ctx context.Context, worktreePath, commit string) error {
	if strings.TrimSpace(commit) == "" {
		commit = "HEAD"
	}
	if _, err := runGit(ctx, worktreePath, "reset", "--hard", commit); err != nil {
		return fmt.Errorf("git reset %s: %w", commit, err)
	}
	if _, err := runGit(ctx, worktreePath, "clean", "-fd", "--exclude="+config.LoopDirName+"/state"); err != nil {
		return fmt.Errorf("git clean: %w", err)
	}
	return nil
}

// ChangedFiles returns sorted modified and untracked file paths relative to worktreePath since sinceCommit.
func (m *GitManager) ChangedFiles(ctx context.Context, worktreePath, sinceCommit string) ([]string, error) {
	statePrefix := config.LoopDirName + "/state/"
	seen := make(map[string]struct{})
	addLines := func(raw string) {
		for _, line := range strings.Split(raw, "\n") {
			f := filepath.ToSlash(strings.TrimSpace(line))
			if f == "" || strings.HasPrefix(f, statePrefix) {
				continue
			}
			seen[f] = struct{}{}
		}
	}

	var diffArgs []string
	if sinceCommit != "" {
		diffArgs = []string{"-c", "core.quotepath=false", "diff", "--name-only", sinceCommit}
	} else {
		diffArgs = []string{"-c", "core.quotepath=false", "diff", "--name-only"}
	}
	diffOut, err := runGit(ctx, worktreePath, diffArgs...)
	if err != nil {
		return nil, fmt.Errorf("list changed files: %w", err)
	}
	addLines(diffOut)

	untrackedOut, err := runGit(ctx, worktreePath, "-c", "core.quotepath=false", "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return nil, fmt.Errorf("list untracked files: %w", err)
	}
	addLines(untrackedOut)

	files := make([]string, 0, len(seen))
	for f := range seen {
		files = append(files, f)
	}
	sort.Strings(files)
	return files, nil
}

// FileHistory reports whether file already existed at baseCommit (historical code) and its last commit summary.
func (m *GitManager) FileHistory(ctx context.Context, worktreePath, baseCommit, file string) (bool, string) {
	if m == nil {
		return false, ""
	}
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
	untrackedOut, err := runGit(ctx, worktreePath, "-c", "core.quotepath=false", "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return nil, fmt.Errorf("git ls-files: %w", err)
	}

	statePrefix := config.LoopDirName + "/state/"
	seen := make(map[string]struct{})
	var candidates []string
	for _, raw := range []string{unstagedOut, stagedOut, untrackedOut} {
		for _, line := range strings.Split(raw, "\n") {
			file := strings.TrimSpace(line)
			if file == "" || strings.HasPrefix(filepath.ToSlash(file), statePrefix) {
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

// CheckVerifiedHead rejects stale or missing verification evidence.
func (m *GitManager) CheckVerifiedHead(ctx context.Context, dir, verified string) error {
	head, err := m.HeadCommit(ctx, dir)
	if err != nil {
		return err
	}
	if verified == "" || verified != head {
		return fmt.Errorf("merge blocked: current HEAD has not passed verification")
	}
	return nil
}

// Cleanup optionally merges loop/<task> into the current branch, removes the worktree, and deletes the branch.
func (m *GitManager) Cleanup(ctx context.Context, taskName string, merge, force bool) (result error) {
	wtPath, err := m.FindWorktree(ctx, taskName)
	if err != nil {
		return err
	}
	if wtPath == "" {
		return fmt.Errorf("no registered worktree for %s", BranchName(taskName))
	}
	branch := BranchName(taskName)
	logger := runlog.From(ctx)
	if err := excludeDir(ctx, m.RootDir, config.LoopDirName+"/state"); err != nil {
		return fmt.Errorf("exclude evidence from Git, worktree preserved at %s: %w", wtPath, err)
	}
	var verified string
	if merge {
		ev, err := state.Load(wtPath, taskName)
		if err != nil {
			return err
		}
		verified = ev.VerifiedCommit
		if err := m.CheckVerifiedHead(ctx, wtPath, verified); err != nil {
			return err
		}
		status, err := runGit(ctx, wtPath, "status", "--porcelain", "--untracked-files=all", "--ignore-submodules=none")
		if err != nil {
			return err
		}
		if status != "" {
			return fmt.Errorf("merge blocked: uncommitted changes in worktree %s", wtPath)
		}
	}
	archive, err := state.Archive(m.RootDir, wtPath, taskName)
	if err != nil {
		return fmt.Errorf("archive evidence, worktree preserved at %s: %w", wtPath, err)
	}
	merged := false
	if archive != "" {
		_ = level.Info(logger).Log("msg", "evidence archived", "task", taskName, "path", archive)
		defer func() {
			outcome := map[string]bool{"merge_requested": merge, "merged": merged, "cleanup_succeeded": result == nil}
			if err := state.SaveJSON(filepath.Join(archive, "cleanup.json"), outcome); err != nil {
				result = errors.Join(result, fmt.Errorf("record cleanup outcome in %s: %w", archive, err))
			}
		}()
	}

	if merge {
		_ = level.Info(logger).Log("msg", "merging worktree", "branch", branch)
		if _, err := runGit(ctx, m.RootDir, "merge", "--no-ff", verified, "-m", "Merge "+branch); err != nil {
			return fmt.Errorf("merge branch %s: %w", branch, err)
		}
		merged = true
	}
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, wtPath)
	if _, err := runGit(ctx, m.RootDir, args...); err != nil {
		return fmt.Errorf("remove worktree: %w", err)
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
	_ = level.Info(logger).Log("msg", "worktree cleaned", "branch", branch, "merged", merged)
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
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		return stdout.String(), fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, msg)
	}
	return stdout.String(), nil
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
		if info.IsDir() {
			if rel == "state" || rel == "worktrees" {
				return filepath.SkipDir
			}
			// Custom worktrees may also live below .loop, including older locations.
			if _, err := os.Lstat(filepath.Join(path, ".git")); err == nil {
				return filepath.SkipDir
			} else if !os.IsNotExist(err) {
				return err
			}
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
