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
	"time"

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

// CurrentBranch returns the checked-out branch name in RootDir, or empty string if detached.
func (m *GitManager) CurrentBranch(ctx context.Context) (string, error) {
	out, err := runGit(ctx, m.RootDir, "branch", "--show-current")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// BranchExists reports whether refs/heads/<branch> exists in RootDir.
func (m *GitManager) BranchExists(ctx context.Context, branch string) (bool, error) {
	return m.branchExists(ctx, branch)
}

// EnsureBranch creates branch at startPoint (default HEAD) if it does not already exist,
// without switching the caller's checked-out branch.
func (m *GitManager) EnsureBranch(ctx context.Context, branch, startPoint string) error {
	exists, err := m.branchExists(ctx, branch)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	if strings.TrimSpace(startPoint) == "" {
		startPoint = "HEAD"
	}
	if _, err := runGit(ctx, m.RootDir, "branch", branch, startPoint); err != nil {
		return fmt.Errorf("create branch %s at %s: %w", branch, startPoint, err)
	}
	return nil
}

// MergeBranch merges branch into the currently checked-out branch with --no-ff.
func (m *GitManager) MergeBranch(ctx context.Context, branch, msg string) error {
	if strings.TrimSpace(msg) == "" {
		msg = "Merge " + branch
	}
	if _, err := runGit(ctx, m.RootDir, "merge", "--no-ff", branch, "-m", msg); err != nil {
		return fmt.Errorf("merge branch %s: %w", branch, err)
	}
	return nil
}

// DeleteBranch deletes a local branch using -d (or -D when force is true).
func (m *GitManager) DeleteBranch(ctx context.Context, branch string, force bool) error {
	flag := "-d"
	if force {
		flag = "-D"
	}
	if _, err := runGit(ctx, m.RootDir, "branch", flag, branch); err != nil {
		return fmt.Errorf("delete branch %s: %w", branch, err)
	}
	return nil
}

// MergeCommitIntoBranch merges commitSHA into targetBranch without modifying the caller's
// checked-out branch (when targetBranch is not currently checked out, it uses a temporary worktree).
func (m *GitManager) MergeCommitIntoBranch(ctx context.Context, targetBranch, commitSHA, msg string) error {
	if strings.TrimSpace(commitSHA) == "" {
		return fmt.Errorf("commit SHA is required for merge into %s", targetBranch)
	}
	if strings.TrimSpace(msg) == "" {
		msg = "Merge " + commitSHA
	}
	current, err := m.CurrentBranch(ctx)
	if err != nil {
		return err
	}
	if current == targetBranch {
		if _, err := runGit(ctx, m.RootDir, "merge", "--no-ff", commitSHA, "-m", msg); err != nil {
			return fmt.Errorf("merge %s into %s: %w", commitSHA, targetBranch, err)
		}
		return nil
	}

	tmpDir, err := os.MkdirTemp("", "looper-integrate-*")
	if err != nil {
		return fmt.Errorf("create temp integration worktree dir: %w", err)
	}
	// git worktree add requires a non-existing path or empty dir; remove the placeholder first.
	// Ignore removal error because git worktree add will fail explicitly if the path is unusable.
	_ = os.RemoveAll(tmpDir)
	defer func() {
		// Best-effort teardown so cleanup errors do not mask the merge result.
		_, _ = runGit(context.WithoutCancel(ctx), m.RootDir, "worktree", "remove", "--force", tmpDir)
		_, _ = runGit(context.WithoutCancel(ctx), m.RootDir, "worktree", "prune")
		_ = os.RemoveAll(tmpDir)
	}()

	if _, err := runGit(ctx, m.RootDir, "worktree", "add", tmpDir, targetBranch); err != nil {
		return fmt.Errorf("checkout integration branch %s: %w", targetBranch, err)
	}
	if _, err := runGit(ctx, tmpDir, "merge", "--no-ff", commitSHA, "-m", msg); err != nil {
		return fmt.Errorf("merge %s into %s: %w", commitSHA, targetBranch, err)
	}
	return nil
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
	return m.create(ctx, taskName, false, "HEAD")
}

// CreateDAG creates a node worktree, allowing safe retries only for DAG tasks.
func (m *GitManager) CreateDAG(ctx context.Context, taskName string) (string, error) {
	return m.CreateDAGFrom(ctx, taskName, "HEAD")
}

// CreateDAGFrom creates a DAG node worktree starting at startRef (defaults to HEAD).
func (m *GitManager) CreateDAGFrom(ctx context.Context, taskName, startRef string) (string, error) {
	if !strings.HasPrefix(taskName, "dag-") || taskName == "dag-" || strings.Contains(taskName, "/") {
		return "", fmt.Errorf("invalid DAG task name %q", taskName)
	}
	if strings.TrimSpace(startRef) == "" {
		startRef = "HEAD"
	}
	return m.create(ctx, taskName, true, startRef)
}

func (m *GitManager) create(ctx context.Context, taskName string, dag bool, startRef string) (string, error) {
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

	if _, err := runGit(ctx, m.RootDir, "worktree", "add", branchFlag, branch, wtPath, startRef); err != nil {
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

// DirtyFileCount returns the number of uncommitted or untracked files in worktreePath (excluding .loop/state/).
func DirtyFileCount(ctx context.Context, worktreePath string) (int, error) {
	out, err := runGit(ctx, worktreePath, "-c", "core.quotepath=false", "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return 0, fmt.Errorf("count dirty files: %w", err)
	}
	statePrefix := config.LoopDirName + "/state/"
	count := 0
	for _, line := range strings.Split(out, "\n") {
		if len(line) < 4 {
			continue
		}
		file := filepath.ToSlash(strings.TrimSpace(line[3:]))
		if file == "" || strings.HasPrefix(file, statePrefix) {
			continue
		}
		count++
	}
	return count, nil
}

// AgentProgressProbe returns a heartbeat probe reporting redacted I/O activity and worktree dirty count.
// The git status check is bounded by a short timeout so it cannot stall finish() on exit.
func AgentProgressProbe(ctx context.Context, workDir string, activity *runlog.Activity) func() []any {
	return func() []any {
		kvs := activity.Fields()
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if dirty, err := DirtyFileCount(probeCtx, workDir); err == nil {
			kvs = append(kvs, "dirty_files", dirty)
		}
		return kvs
	}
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

// GuardProtected checks unstaged and staged git diffs and reverts any baseline (HEAD) file matching patterns.
// Newly created files are allowed by default to stay consistent with SHA-256 baseline tamper checks.
func (m *GitManager) GuardProtected(ctx context.Context, worktreePath string, patterns []string) ([]string, error) {
	return m.GuardProtectedWithOptions(ctx, worktreePath, patterns, false)
}

// GuardProtectedWithOptions checks protected files matching patterns. When protectNewFiles is true,
// newly added staged and untracked matching files are also deleted and reported as violations.
func (m *GitManager) GuardProtectedWithOptions(ctx context.Context, worktreePath string, patterns []string, protectNewFiles bool) ([]string, error) {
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
	sources := []string{unstagedOut, stagedOut}
	if protectNewFiles {
		untrackedOut, err := runGit(ctx, worktreePath, "-c", "core.quotepath=false", "ls-files", "--others", "--exclude-standard")
		if err != nil {
			return nil, fmt.Errorf("git ls-files: %w", err)
		}
		sources = append(sources, untrackedOut)
	}

	statePrefix := config.LoopDirName + "/state/"
	seen := make(map[string]struct{})
	var candidates []string
	for _, raw := range sources {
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
		if _, headErr := runGit(ctx, worktreePath, "cat-file", "-e", "HEAD:"+normalized); headErr == nil {
			if _, err := runGit(ctx, worktreePath, "reset", "HEAD", "--", file); err != nil {
				return violated, fmt.Errorf("unstage protected file %s: %w", file, err)
			}
			if _, err := runGit(ctx, worktreePath, "checkout", "--", file); err != nil {
				return violated, fmt.Errorf("revert protected file %s: %w", file, err)
			}
			violated = append(violated, file)
			continue
		}
		if !protectNewFiles {
			continue
		}
		if _, err := runGit(ctx, worktreePath, "reset", "HEAD", "--", file); err != nil {
			return violated, fmt.Errorf("unstage protected file %s: %w", file, err)
		}
		target := filepath.Join(worktreePath, filepath.FromSlash(file))
		if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
			return violated, fmt.Errorf("remove newly added protected file %s: %w", file, err)
		}
		violated = append(violated, file)
	}
	return violated, nil
}

// SavePatch writes a unified binary diff of tracked changes since baseCommit and untracked files
// (excluding .loop/state/) to destPath. It returns (false, nil) when there are no changes to save.
func (m *GitManager) SavePatch(ctx context.Context, worktreePath, baseCommit, destPath string) (bool, error) {
	ref := strings.TrimSpace(baseCommit)
	if ref == "" {
		ref = "HEAD"
	}
	stateExclude := ":(exclude,glob)**/" + config.LoopDirName + "/state/**"
	var patch bytes.Buffer
	trackedDiff, err := runGit(ctx, worktreePath, "-c", "core.quotepath=false", "diff", "--binary", ref, "--", ".", stateExclude)
	if err != nil {
		return false, fmt.Errorf("generate tracked diff against %s: %w", ref, err)
	}
	patch.WriteString(trackedDiff)

	untrackedOut, err := runGit(ctx, worktreePath, "-c", "core.quotepath=false", "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return false, fmt.Errorf("list untracked files for patch: %w", err)
	}
	statePrefix := config.LoopDirName + "/state/"
	for _, line := range strings.Split(untrackedOut, "\n") {
		file := strings.TrimSpace(line)
		if file == "" || strings.HasPrefix(filepath.ToSlash(file), statePrefix) {
			continue
		}
		diff, diffErr := runGitAllowExitOne(ctx, worktreePath, "-c", "core.quotepath=false", "diff", "--no-index", "--binary", "--", "/dev/null", file)
		if diffErr != nil {
			_ = level.Warn(runlog.From(ctx)).Log("msg", "skipping unreadable untracked file in backup patch", "file", file, "err", diffErr.Error())
			continue
		}
		patch.WriteString(diff)
	}
	if patch.Len() == 0 {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return false, fmt.Errorf("mkdir patch dir: %w", err)
	}
	tmp := destPath + ".tmp"
	if err := os.WriteFile(tmp, patch.Bytes(), 0o600); err != nil {
		return false, fmt.Errorf("write temp patch %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, destPath); err != nil {
		// Best-effort temp cleanup; preserve the rename error as the primary failure.
		_ = os.Remove(tmp)
		return false, fmt.Errorf("finalize patch %s: %w", destPath, err)
	}
	return true, nil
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

type cleanupOutcome struct {
	MergeRequested   bool   `json:"merge_requested"`
	Merged           bool   `json:"merged"`
	MergedInto       string `json:"merged_into,omitempty"`
	CleanupSucceeded bool   `json:"cleanup_succeeded"`
}

// Cleanup optionally merges loop/<task> into the current branch, removes the worktree, and deletes the branch.
func (m *GitManager) Cleanup(ctx context.Context, taskName string, merge, force bool) error {
	return m.cleanup(ctx, taskName, merge, force, "")
}

// CleanupAfterMerge archives and removes a worktree whose commit was already merged into mergedInto,
// recording merged=true and merged_into accurately in logs and cleanup.json.
func (m *GitManager) CleanupAfterMerge(ctx context.Context, taskName, mergedInto string) error {
	return m.cleanup(ctx, taskName, false, true, mergedInto)
}

func (m *GitManager) cleanup(ctx context.Context, taskName string, merge, force bool, mergedInto string) (result error) {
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
	merged := mergedInto != ""
	mergeRequested := merge || mergedInto != ""
	if archive != "" {
		_ = level.Info(logger).Log("msg", "evidence archived", "task", taskName, "path", archive)
		defer func() {
			outcome := cleanupOutcome{
				MergeRequested:   mergeRequested,
				Merged:           merged,
				MergedInto:       mergedInto,
				CleanupSucceeded: result == nil,
			}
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
	if err := m.removeWorktreeIdempotent(ctx, taskName, wtPath, force); err != nil {
		return fmt.Errorf("remove worktree: %w", err)
	}

	if _, err := runGit(ctx, m.RootDir, "worktree", "prune"); err != nil {
		return fmt.Errorf("prune worktree: %w", err)
	}

	delFlag := "-d"
	if force {
		delFlag = "-D"
	}
	if err := runGitWithRetry(ctx, m.RootDir, []string{"branch", delFlag, branch}, runGit, nil); err != nil {
		return fmt.Errorf("delete branch %s: %w", branch, err)
	}
	logFields := []any{"msg", "worktree cleaned", "branch", branch, "merged", merged}
	if mergedInto != "" {
		logFields = append(logFields, "merged_into", mergedInto)
	}
	_ = level.Info(logger).Log(logFields...)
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

func isNotWorkingTreeErr(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "is not a working tree")
}

// removeWorktreeIdempotent retries transient removal locks while treating an already
// unregistered worktree (common on Windows when git unregisters metadata before failing
// to delete a locked residual directory) as removed so prune and branch cleanup proceed.
func (m *GitManager) removeWorktreeIdempotent(ctx context.Context, taskName, wtPath string, force bool) error {
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, wtPath)
	return m.removeWorktreeWithCheck(ctx, args, wtPath, func() (bool, error) {
		reg, err := m.registeredWorktree(ctx, taskName)
		if err != nil {
			return false, err
		}
		return reg == "", nil
	}, runGit)
}

var retryBackoffs = []time.Duration{200 * time.Millisecond, 500 * time.Millisecond, time.Second}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	select {
	case <-ctx.Done():
		timer.Stop()
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func removeAllWithRetry(ctx context.Context, path string, removeFn func(string) error) error {
	var err error
	for attempt := 0; attempt <= len(retryBackoffs); attempt++ {
		if err = removeFn(path); err == nil {
			return nil
		}
		if attempt == len(retryBackoffs) {
			break
		}
		if ctxErr := sleepWithContext(ctx, retryBackoffs[attempt]); ctxErr != nil {
			return errors.Join(err, ctxErr)
		}
	}
	return err
}

func (m *GitManager) removeWorktreeWithCheck(
	ctx context.Context,
	args []string,
	wtPath string,
	isUnregistered func() (bool, error),
	execGit func(context.Context, string, ...string) (string, error),
) error {
	logger := runlog.From(ctx)
	return runGitWithRetry(ctx, m.RootDir, args, execGit, func(err error) bool {
		if !isNotWorkingTreeErr(err) {
			return false
		}
		unreg, checkErr := isUnregistered()
		if checkErr != nil {
			_ = level.Warn(logger).Log("msg", "failed to verify worktree registration after remove error", "worktree", wtPath, "err", checkErr.Error())
			return false
		}
		if !unreg {
			return false
		}
		_ = level.Warn(logger).Log("msg", "worktree already unregistered; proceeding with cleanup", "worktree", wtPath)
		if rmErr := removeAllWithRetry(ctx, wtPath, os.RemoveAll); rmErr != nil {
			_ = level.Warn(logger).Log("msg", "residual worktree directory could not be removed", "worktree", wtPath, "err", rmErr.Error())
		}
		return true
	})
}

func runGitWithRetry(
	ctx context.Context,
	rootDir string,
	args []string,
	execGit func(context.Context, string, ...string) (string, error),
	handled func(error) bool,
) error {
	var err error
	for attempt := 0; attempt <= len(retryBackoffs); attempt++ {
		if _, err = execGit(ctx, rootDir, args...); err == nil {
			return nil
		}
		if handled != nil && handled(err) {
			return nil
		}
		if attempt == len(retryBackoffs) {
			break
		}
		if ctxErr := sleepWithContext(ctx, retryBackoffs[attempt]); ctxErr != nil {
			return errors.Join(err, ctxErr)
		}
	}
	return err
}

func runGitAllowExitOne(ctx context.Context, dir string, args ...string) (string, error) {
	return runGitExit(ctx, dir, true, args...)
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	return runGitExit(ctx, dir, false, args...)
}

func runGitExit(ctx context.Context, dir string, allowExitOne bool, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if allowExitOne {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
				return stdout.String(), nil
			}
		}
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
