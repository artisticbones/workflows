package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func initTempGitRepo(t *testing.T) string {
	t.Helper()
	// Use a parent dir so ../wt-<task> stays inside t.TempDir() and is auto-cleaned.
	parent := t.TempDir()
	// Git marks .git/objects files read-only on Windows; clear read-only bits before TempDir RemoveAll.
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
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	ctx := context.Background()
	mustGit := func(args ...string) {
		t.Helper()
		if _, err := runGit(ctx, repo, args...); err != nil {
			t.Fatalf("git %v failed: %v", args, err)
		}
	}
	mustGit("init")
	mustGit("config", "user.email", "test@example.com")
	mustGit("config", "user.name", "Test User")

	if err := os.WriteFile(filepath.Join(repo, "foo_test.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatalf("write foo_test.go: %v", err)
	}
	mustGit("add", "-A")
	mustGit("commit", "-m", "initial commit")
	return repo
}

func TestGitManager_GuardProtected(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		modifyFile   string
		patterns     []string
		wantViolated []string
	}{
		{
			name:         "AC-02 reverts modified protected test file",
			modifyFile:   "foo_test.go",
			patterns:     []string{`_test\.go$`},
			wantViolated: []string{"foo_test.go"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repo := initTempGitRepo(t)
			target := filepath.Join(repo, tt.modifyFile)
			if err := os.WriteFile(target, []byte("package main // tampered\n"), 0o644); err != nil {
				t.Fatalf("tamper file: %v", err)
			}

			mgr := NewGitManager(repo)
			violated, err := mgr.GuardProtected(context.Background(), repo, tt.patterns)
			if err != nil {
				t.Fatalf("GuardProtected() error = %v", err)
			}
			if len(violated) != len(tt.wantViolated) || violated[0] != tt.wantViolated[0] {
				t.Fatalf("GuardProtected() = %v, want %v", violated, tt.wantViolated)
			}

			statusOut, err := runGit(context.Background(), repo, "status", "--porcelain")
			if err != nil {
				t.Fatalf("git status error = %v", err)
			}
			if strings.TrimSpace(statusOut) != "" {
				t.Fatalf("expected clean git status after revert, got %q", statusOut)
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
			if err != nil {
				t.Fatalf("Create() error = %v", err)
			}
			if _, err := os.Stat(wtPath); err != nil {
				t.Fatalf("worktree dir missing after Create(): %v", err)
			}

			if err := mgr.Cleanup(ctx, tt.taskName, false, true); err != nil {
				t.Fatalf("Cleanup() error = %v", err)
			}
			if _, err := os.Stat(wtPath); !os.IsNotExist(err) {
				t.Fatalf("worktree dir still exists after Cleanup()")
			}
			if out, err := runGit(ctx, repo, "branch", "--list", BranchName(tt.taskName)); err != nil || strings.TrimSpace(out) != "" {
				t.Fatalf("expected branch %s deleted, got %q (err=%v)", BranchName(tt.taskName), out, err)
			}
		})
	}
}
