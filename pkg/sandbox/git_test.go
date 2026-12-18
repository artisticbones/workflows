package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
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
			name:         "AC-02c removes newly added and staged protected test file without error",
			modifyFile:   "new_test.go",
			stage:        true,
			newFile:      true,
			patterns:     []string{`_test\.go$`},
			wantViolated: []string{"new_test.go"},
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
			violated, err := mgr.GuardProtected(context.Background(), repo, tt.patterns)
			require.NoError(t, err)
			require.Equal(t, tt.wantViolated, violated)

			statusOut, err := runGit(context.Background(), repo, "status", "--porcelain")
			require.NoError(t, err)
			require.Empty(t, strings.TrimSpace(statusOut))

			if tt.newFile {
				_, statErr := os.Stat(target)
				require.True(t, os.IsNotExist(statErr))
			}
		})
	}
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

func TestGitManager_CreateReplacesStaleTask(t *testing.T) {
	t.Parallel()

	repo := initTempGitRepo(t)
	mgr := NewGitManager(repo)
	ctx := context.Background()

	first, err := mgr.Create(ctx, "retry-task")
	require.NoError(t, err)
	second, err := mgr.Create(ctx, "retry-task")
	require.NoError(t, err)
	require.Equal(t, first, second)
	require.DirExists(t, second)

	// A failed process can leave the branch registered while its directory is
	// gone. The next retry must prune that registration and recreate the task.
	require.NoError(t, os.RemoveAll(second))
	third, err := mgr.Create(ctx, "retry-task")
	require.NoError(t, err)
	require.Equal(t, second, third)
	require.DirExists(t, third)
	require.NoError(t, mgr.Cleanup(ctx, "retry-task", false, true))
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
	for _, task := range []string{"", "..", "../outside", "a/../../escape", "a/../b"} {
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
