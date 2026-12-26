package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"

	"github.com/artisticbones/workflows/internal/runlog"
	"github.com/artisticbones/workflows/pkg/state"
)

func initTempGitRepo(t *testing.T) string {
	t.Helper()
	parent := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.Walk(parent, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			if info.IsDir() {
				_ = os.Chmod(path, 0o755)
			} else {
				_ = os.Chmod(path, 0o644)
			}
			return nil
		})
	})

	repo := filepath.Join(parent, "repo")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".loop"), 0o755))

	ctx := context.Background()
	mustGit := func(args ...string) {
		t.Helper()
		_, err := runGit(ctx, repo, args...)
		require.NoError(t, err)
	}
	mustGit("init")
	mustGit("config", "user.email", "test@example.com")
	mustGit("config", "user.name", "Test User")

	require.NoError(t, os.WriteFile(filepath.Join(repo, ".loop", "SPEC.md"), []byte("# SPEC\noriginal\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "foo_test.go"), []byte("package main\n"), 0o644))
	mustGit("add", "-A")
	mustGit("commit", "-m", "initial commit")
	return repo
}

func TestGitManager_GuardProtected(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		modifyFile   string
		stage        bool
		newFile      bool
		protectNew   bool
		patterns     []string
		wantViolated []string
	}{
		{
			name:         "AC-02 reverts modified protected test file",
			modifyFile:   "foo_test.go",
			patterns:     []string{`_test\.go$`},
			wantViolated: []string{"foo_test.go"},
		},
		{
			name:         "AC-02b reverts staged modification to target repo .loop/SPEC.md",
			modifyFile:   ".loop/SPEC.md",
			stage:        true,
			patterns:     []string{`^\.loop/SPEC\.md$`},
			wantViolated: []string{".loop/SPEC.md"},
		},
		{
			name:         "AC-02c allows newly added and staged protected test file by default",
			modifyFile:   "new_test.go",
			stage:        true,
			newFile:      true,
			patterns:     []string{`_test\.go$`},
			wantViolated: nil,
		},
		{
			name:         "AC-02d allows newly added untracked protected test file by default",
			modifyFile:   "untracked_test.go",
			stage:        false,
			newFile:      true,
			patterns:     []string{`_test\.go$`},
			wantViolated: nil,
		},
		{
			name:         "AC-02e removes newly added staged protected test file when protect_new_files is true",
			modifyFile:   "new_optin_test.go",
			stage:        true,
			newFile:      true,
			protectNew:   true,
			patterns:     []string{`_test\.go$`},
			wantViolated: []string{"new_optin_test.go"},
		},
		{
			name:         "AC-02f removes newly added untracked protected test file when protect_new_files is true",
			modifyFile:   "untracked_optin_test.go",
			stage:        false,
			newFile:      true,
			protectNew:   true,
			patterns:     []string{`_test\.go$`},
			wantViolated: []string{"untracked_optin_test.go"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repo := initTempGitRepo(t)
			target := filepath.Join(repo, filepath.FromSlash(tt.modifyFile))
			require.NoError(t, os.WriteFile(target, []byte("package main // tampered\n"), 0o644))
			if tt.stage {
				_, err := runGit(context.Background(), repo, "add", tt.modifyFile)
				require.NoError(t, err)
			}

			mgr := NewGitManager(repo)
			var (
				violated []string
				err      error
			)
			if tt.protectNew {
				violated, err = mgr.GuardProtectedWithOptions(context.Background(), repo, tt.patterns, true)
			} else {
				violated, err = mgr.GuardProtected(context.Background(), repo, tt.patterns)
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantViolated, violated)

			if tt.newFile && !tt.protectNew {
				require.FileExists(t, target)
				return
			}
			statusOut, err := runGit(context.Background(), repo, "status", "--porcelain")
			require.NoError(t, err)
			require.Empty(t, strings.TrimSpace(statusOut))

			if tt.newFile && tt.protectNew {
				_, statErr := os.Stat(target)
				require.True(t, os.IsNotExist(statErr))
			}
		})
	}
}

func TestGitManager_SavePatch(t *testing.T) {
	t.Parallel()

	repo := initTempGitRepo(t)
	mgr := NewGitManager(repo)
	ctx := t.Context()
	base, err := mgr.HeadCommit(ctx, repo)
	require.NoError(t, err)

	patchPath := filepath.Join(repo, ".loop", "state", "t1", "changes.patch")
	saved, err := mgr.SavePatch(ctx, repo, base, patchPath)
	require.NoError(t, err)
	require.False(t, saved)
	require.NoFileExists(t, patchPath)

	require.NoError(t, os.WriteFile(filepath.Join(repo, "foo_test.go"), []byte("package main\n// updated\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "brand_new.go"), []byte("package main\nfunc Hi() {}\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".loop", "state", "t1"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".loop", "state", "t1", "evidence.json"), []byte("{}"), 0o644))

	saved, err = mgr.SavePatch(ctx, repo, base, patchPath)
	require.NoError(t, err)
	require.True(t, saved)
	raw, err := os.ReadFile(patchPath)
	require.NoError(t, err)
	text := string(raw)
	require.Contains(t, text, "foo_test.go")
	require.Contains(t, text, "// updated")
	require.Contains(t, text, "brand_new.go")
	require.Contains(t, text, "func Hi() {}")
	require.NotContains(t, text, "evidence.json")
}

func TestGitManager_WorktreeLifecycle(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		taskName string
	}{
		{
			name:     "AC-07 create and cleanup worktree",
			taskName: "demo-task",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repo := initTempGitRepo(t)
			mgr := NewGitManager(repo)
			ctx := context.Background()

			wtPath, err := mgr.Create(ctx, tt.taskName)
			require.NoError(t, err)
			_, err = os.Stat(wtPath)
			require.NoError(t, err)

			require.NoError(t, mgr.Cleanup(ctx, tt.taskName, false, true))
			_, err = os.Stat(wtPath)
			require.True(t, os.IsNotExist(err))

			out, err := runGit(ctx, repo, "branch", "--list", BranchName(tt.taskName))
			require.NoError(t, err)
			require.Empty(t, strings.TrimSpace(out))
		})
	}
}

func TestGitManager_CheckpointSkipsEmptyCommit(t *testing.T) {
	t.Parallel()

	repo := initTempGitRepo(t)
	mgr := NewGitManager(repo)
	ctx := t.Context()

	before, err := mgr.HeadCommit(ctx, repo)
	require.NoError(t, err)

	// Clean worktree: Checkpoint must skip creating an empty commit.
	require.NoError(t, mgr.Checkpoint(ctx, repo, "loop: stage build passed"))
	afterEmpty, err := mgr.HeadCommit(ctx, repo)
	require.NoError(t, err)
	require.Equal(t, before, afterEmpty)

	// Real change: Checkpoint must commit it.
	require.NoError(t, os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\n"), 0o644))
	require.NoError(t, mgr.Checkpoint(ctx, repo, "loop: stage unit passed"))
	afterChange, err := mgr.HeadCommit(ctx, repo)
	require.NoError(t, err)
	require.NotEqual(t, before, afterChange)

	subject, err := runGit(ctx, repo, "log", "-1", "--format=%s")
	require.NoError(t, err)
	require.Equal(t, "loop: stage unit passed", strings.TrimSpace(subject))

	// Subsequent clean stage: still no empty commit.
	require.NoError(t, mgr.Checkpoint(ctx, repo, "loop: stage build passed"))
	afterSecondEmpty, err := mgr.HeadCommit(ctx, repo)
	require.NoError(t, err)
	require.Equal(t, afterChange, afterSecondEmpty)

	// Create still records its initial snapshot commit even without changes.
	wt, err := mgr.Create(ctx, "snap-empty")
	require.NoError(t, err)
	wtSubject, err := runGit(ctx, wt, "log", "-1", "--format=%s")
	require.NoError(t, err)
	require.Equal(t, initialSnapshot, strings.TrimSpace(wtSubject))
}

func TestGitManager_CreateDAGReplacesSafeLeftovers(t *testing.T) {
	t.Parallel()

	repo := initTempGitRepo(t)
	mgr := NewGitManager(repo)
	ctx := context.Background()

	const task = "dag-retry"
	first, err := mgr.CreateDAG(ctx, task)
	require.NoError(t, err)
	second, err := mgr.CreateDAG(ctx, task)
	require.NoError(t, err)
	require.Equal(t, first, second)
	require.DirExists(t, second)

	// A failed process can leave the branch registered while its directory is
	// gone. The next retry must remove just that registration.
	require.NoError(t, os.RemoveAll(second))
	third, err := mgr.CreateDAG(ctx, task)
	require.NoError(t, err)
	require.Equal(t, second, third)
	require.DirExists(t, third)
	require.NoError(t, mgr.Cleanup(ctx, task, false, true))

	// An orphan branch at HEAD and an empty directory can also be reused.
	_, err = runGit(ctx, repo, "branch", BranchName(task), "HEAD")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(first, 0o755))
	fourth, err := mgr.CreateDAG(ctx, task)
	require.NoError(t, err)
	require.Equal(t, first, fourth)
	require.NoError(t, mgr.Cleanup(ctx, task, false, true))
}

func TestGitManager_CreatePreservesExistingTasks(t *testing.T) {
	t.Parallel()
	for _, task := range []string{"ordinary", "dag-retry"} {
		t.Run(task, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			mgr := NewGitManager(initTempGitRepo(t))
			dir, err := mgr.Create(ctx, task)
			require.NoError(t, err)
			file := filepath.Join(dir, "notes.txt")
			require.NoError(t, os.WriteFile(file, []byte("keep"), 0o644))
			_, err = mgr.Create(ctx, task)
			require.Error(t, err)
			require.FileExists(t, file)
			head, err := mgr.HeadCommit(ctx, dir)
			require.NoError(t, err)
			_, err = runGit(ctx, mgr.RootDir, "worktree", "remove", "--force", dir)
			require.NoError(t, err)
			_, err = mgr.Create(ctx, task)
			require.Error(t, err)
			ref, err := runGit(ctx, mgr.RootDir, "rev-parse", BranchName(task))
			require.NoError(t, err)
			require.Equal(t, head, strings.TrimSpace(ref))
		})
	}
}

func TestGitManager_CreateDAGPreservesUnsafeLeftovers(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"unregistered", "modified", "untracked", "ignored", "unmerged", "nonempty snapshot", "locked", "other path"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			mgr := NewGitManager(initTempGitRepo(t))
			const task = "dag-retry"
			dir := mgr.WorktreePath(task)
			if mode == "nonempty snapshot" {
				require.NoError(t, os.WriteFile(filepath.Join(mgr.RootDir, ".loop", "notes.txt"), []byte("keep"), 0o644))
			}
			if mode == "unregistered" {
				require.NoError(t, os.MkdirAll(dir, 0o755))
			} else {
				var err error
				dir, err = mgr.CreateDAG(ctx, task)
				require.NoError(t, err)
			}
			file := filepath.Join(dir, "notes.txt")
			switch mode {
			case "modified":
				file = filepath.Join(dir, "foo_test.go")
			case "ignored":
				require.NoError(t, os.WriteFile(filepath.Join(mgr.RootDir, ".git", "info", "exclude"), []byte("notes.txt\n"), 0o644))
			case "other path":
				mgr.WorktreeDir = ".loop/elsewhere"
				require.NoError(t, os.MkdirAll(filepath.Dir(mgr.WorktreePath(task)), 0o755))
			case "locked":
				_, err := runGit(ctx, mgr.RootDir, "worktree", "lock", dir)
				require.NoError(t, err)
			}
			switch mode {
			case "nonempty snapshot":
				file = filepath.Join(dir, ".loop", "notes.txt")
			case "locked", "other path":
				file = filepath.Join(dir, "foo_test.go")
			default:
				require.NoError(t, os.WriteFile(file, []byte("keep"), 0o644))
			}
			if mode == "unmerged" {
				require.NoError(t, mgr.Checkpoint(ctx, dir, "keep this commit"))
			}
			before, err := os.ReadFile(file)
			require.NoError(t, err)
			_, err = mgr.CreateDAG(ctx, task)
			require.Error(t, err)
			after, err := os.ReadFile(file)
			require.NoError(t, err)
			require.Equal(t, before, after)
			if mode != "unregistered" {
				found, err := mgr.FindWorktree(ctx, task)
				require.NoError(t, err)
				require.NotEmpty(t, found)
			}
		})
	}
}

func TestWorktreeLocations(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"default", "legacy", "absolute", "nested"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			repo := initTempGitRepo(t)
			mgr := NewGitManager(repo)
			want := filepath.Join(repo, ".loop", "worktrees", "a")
			switch mode {
			case "legacy":
				mgr.WorktreeDir = ".."
				want = filepath.Join(filepath.Dir(repo), "wt-a")
			case "absolute":
				mgr.WorktreeDir = filepath.Join(filepath.Dir(repo), "external tasks")
				want = filepath.Join(mgr.WorktreeDir, "a")
			case "nested":
				mgr.WorktreeDir = ".loop/custom"
				want = filepath.Join(repo, ".loop", "custom", "a")
			}
			ctx := t.Context()
			dir, err := mgr.Create(ctx, "a")
			require.NoError(t, err)
			require.Equal(t, want, dir)
			require.NoDirExists(t, filepath.Join(dir, ".loop", "worktrees"))
			require.NoDirExists(t, filepath.Join(dir, ".loop", "custom", "a"))
			status, err := runGit(ctx, repo, "status", "--porcelain")
			require.NoError(t, err)
			require.Empty(t, status)
			mgr.WorktreeDir = "changed"
			found, err := mgr.FindWorktree(ctx, "a")
			require.NoError(t, err)
			// Git may expand the Windows short path used by t.TempDir.
			createdInfo, err := os.Stat(dir)
			require.NoError(t, err)
			foundInfo, err := os.Stat(found)
			require.NoError(t, err)
			require.True(t, os.SameFile(createdInfo, foundInfo), "created %q, found %q", dir, found)
			require.NoError(t, mgr.Cleanup(ctx, "a", false, true))
			require.NoDirExists(t, dir)
		})
	}
}

func TestWorktreeIsolation(t *testing.T) {
	t.Parallel()
	repo := initTempGitRepo(t)
	mgr := NewGitManager(repo)
	ctx := t.Context()
	for _, task := range []string{"", "..", "../outside", "a/../../escape", "a/../b", "a..b", "a~1", "bad name", ".hidden", "foo.lock", "foo/.bar", "foo.lock/bar", "foo/bar."} {
		_, err := mgr.Create(ctx, task)
		require.Error(t, err)
	}
	other := NewGitManager(initTempGitRepo(t))
	other.WorktreeDir = filepath.Dir(repo)
	dir, err := other.Create(ctx, "wt-same")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(filepath.Dir(repo), "wt-same"), dir)
	found, err := mgr.FindWorktree(ctx, "same")
	require.NoError(t, err)
	require.Empty(t, found)
	require.Error(t, mgr.Cleanup(ctx, "same", false, true))
	require.DirExists(t, dir)
	require.NoError(t, other.Cleanup(ctx, "wt-same", false, true))
}

func TestRemoveWorktreeWithCheck(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		removeErr      string
		unregistered   bool
		checkErr       error
		wantErr        string
		wantCalls      int
		wantCheckCalls int
		wantDirRemoved bool
	}{
		{
			name:           "unregistered worktree is treated as idempotently removed",
			removeErr:      "exit status 128 (fatal: 'wt' is not a working tree)",
			unregistered:   true,
			wantCalls:      1,
			wantCheckCalls: 1,
			wantDirRemoved: true,
		},
		{
			name:           "still registered worktree retries and returns error",
			removeErr:      "exit status 128 (fatal: 'wt' is not a working tree)",
			unregistered:   false,
			wantErr:        "is not a working tree",
			wantCalls:      4,
			wantCheckCalls: 4,
			wantDirRemoved: false,
		},
		{
			name:           "registration check error retries and returns remove error",
			removeErr:      "exit status 128 (fatal: 'wt' is not a working tree)",
			checkErr:       errors.New("git worktree list failed"),
			wantErr:        "is not a working tree",
			wantCalls:      4,
			wantCheckCalls: 4,
			wantDirRemoved: false,
		},
		{
			name:           "non-working-tree error retries without checking registration",
			removeErr:      "exit status 128 (fatal: permission denied)",
			wantErr:        "permission denied",
			wantCalls:      4,
			wantCheckCalls: 0,
			wantDirRemoved: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			wt := filepath.Join(t.TempDir(), "dag-node")
			require.NoError(t, os.MkdirAll(wt, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(wt, "leftover.txt"), []byte("x"), 0o644))

			mgr := NewGitManager(t.TempDir())
			calls, checkCalls := 0, 0
			err := mgr.removeWorktreeWithCheck(
				t.Context(),
				[]string{"worktree", "remove", "--force", wt},
				wt,
				func() (bool, error) {
					checkCalls++
					return tt.unregistered, tt.checkErr
				},
				func(context.Context, string, ...string) (string, error) {
					calls++
					return "", errors.New(tt.removeErr)
				},
			)
			require.Equal(t, tt.wantCalls, calls)
			require.Equal(t, tt.wantCheckCalls, checkCalls)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			if tt.wantDirRemoved {
				require.NoDirExists(t, wt)
			} else {
				require.DirExists(t, wt)
			}
		})
	}
}

func TestRemoveAllWithRetry(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		failUntil int
		wantCalls int
		wantErr   string
	}{
		{
			name:      "succeeds after transient file lock clears",
			failUntil: 2,
			wantCalls: 2,
		},
		{
			name:      "returns error after exhausting retries",
			failUntil: 10,
			wantCalls: 4,
			wantErr:   "being used by another process",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			calls := 0
			err := removeAllWithRetry(t.Context(), "dummy", func(string) error {
				calls++
				if calls < tt.failUntil {
					return errors.New("being used by another process")
				}
				return nil
			})
			require.Equal(t, tt.wantCalls, calls)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestGitManager_CleanupAfterMergeRecordsMergedInto(t *testing.T) {
	t.Parallel()

	repo := initTempGitRepo(t)
	mgr := NewGitManager(repo)
	var logs bytes.Buffer
	ctx := runlog.WithLogger(t.Context(), log.NewLogfmtLogger(&logs))

	wtPath, err := mgr.CreateDAG(ctx, "dag-A2")
	require.NoError(t, err)
	require.NoError(t, state.Save(wtPath, "dag-A2", &state.Evidence{TaskName: "dag-A2"}))

	const targetBranch = "loop/audio-production"
	require.NoError(t, mgr.CleanupAfterMerge(ctx, "dag-A2", targetBranch))
	require.Contains(t, logs.String(), "merged=true")
	require.Contains(t, logs.String(), "merged_into="+targetBranch)

	arch, err := state.LatestArchive(repo, "dag-A2")
	require.NoError(t, err)
	require.NotEmpty(t, arch)
	raw, err := os.ReadFile(filepath.Join(arch, "cleanup.json"))
	require.NoError(t, err)
	var outcome cleanupOutcome
	require.NoError(t, json.Unmarshal(raw, &outcome))
	require.True(t, outcome.MergeRequested)
	require.True(t, outcome.Merged)
	require.Equal(t, targetBranch, outcome.MergedInto)
	require.True(t, outcome.CleanupSucceeded)
}
