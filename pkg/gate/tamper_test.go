package gate

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/report"
	"github.com/artisticbones/workflows/pkg/sandbox"
	"github.com/artisticbones/workflows/pkg/state"
)

func initTempGitRepoForGate(t *testing.T) (string, func(args ...string)) {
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
	require.NoError(t, os.MkdirAll(repo, 0o755))

	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), "git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, string(out))
	}
	gitRun("init")
	gitRun("config", "user.email", "test@example.com")
	gitRun("config", "user.name", "Test User")
	gitRun("config", "core.autocrlf", "false")
	return repo, gitRun
}

func TestTamper_VerifyAndRestoreProtected_InvariantI1(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		mutate         func(t *testing.T, repo string, gitRun func(args ...string))
		wantViolations int
		wantRestored   bool
	}{
		{
			name:           "clean protected files produce zero violations",
			mutate:         func(t *testing.T, repo string, gitRun func(args ...string)) {},
			wantViolations: 0,
		},
		{
			name: "I1 unstaged modification to protected test file is detected and restored",
			mutate: func(t *testing.T, repo string, gitRun func(args ...string)) {
				require.NoError(t, os.WriteFile(filepath.Join(repo, "foo_test.go"), []byte("package foo\n// tampered\n"), 0o644))
			},
			wantViolations: 1,
			wantRestored:   true,
		},
		{
			name: "I1 staged modification to protected SPEC.md is detected and restored",
			mutate: func(t *testing.T, repo string, gitRun func(args ...string)) {
				require.NoError(t, os.WriteFile(filepath.Join(repo, ".loop", "SPEC.md"), []byte("# tampered spec\n"), 0o644))
				gitRun("add", ".loop/SPEC.md")
			},
			wantViolations: 1,
			wantRestored:   true,
		},
		{
			name: "I1 deleted protected test file is detected and restored",
			mutate: func(t *testing.T, repo string, gitRun func(args ...string)) {
				require.NoError(t, os.Remove(filepath.Join(repo, "foo_test.go")))
			},
			wantViolations: 1,
			wantRestored:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			repo, gitRun := initTempGitRepoForGate(t)
			seedRequiredDocs(t, repo)
			origTest := "package foo\n// original test\n"
			require.NoError(t, os.WriteFile(filepath.Join(repo, "foo_test.go"), []byte(origTest), 0o644))
			gitRun("add", "-A")
			gitRun("commit", "-m", "initial commit")

			cfg := config.DefaultConfig()
			baseline, err := ComputeProtectedHashes(repo, cfg.Gates.EffectiveProtectedRegex())
			require.NoError(t, err)
			require.Contains(t, baseline, "foo_test.go")
			require.Contains(t, baseline, ".loop/SPEC.md")

			require.NoError(t, SaveProtectedHashes(repo, "t1", baseline))
			loaded, err := LoadProtectedHashes(repo, "t1")
			require.NoError(t, err)
			require.Equal(t, baseline, loaded)

			tt.mutate(t, repo, gitRun)

			violations, err := VerifyAndRestoreProtected(context.Background(), repo, loaded)
			require.NoError(t, err)
			require.Len(t, violations, tt.wantViolations)

			if tt.wantViolations > 0 {
				require.Equal(t, tt.wantRestored, violations[0].Restored)
				// Verify git checkout restored original content.
				gotTest, err := os.ReadFile(filepath.Join(repo, "foo_test.go"))
				require.NoError(t, err)
				require.Equal(t, origTest, string(gotTest))

				gotSpec, err := os.ReadFile(filepath.Join(repo, ".loop", "SPEC.md"))
				require.NoError(t, err)
				require.Contains(t, string(gotSpec), "# SPEC.md")
			}
		})
	}
}

func TestGateRunner_FailsAndRestoresOnTamperedProtectedFile(t *testing.T) {
	t.Parallel()

	repo, gitRun := initTempGitRepoForGate(t)
	seedRequiredDocs(t, repo)
	origTest := "package app\n// original\n"
	require.NoError(t, os.WriteFile(filepath.Join(repo, "app_test.go"), []byte(origTest), 0o644))

	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.Stages = nil
	cfg.Gates.TestCmd = okCmd()
	gitRun("add", "-A")
	gitRun("commit", "-m", "init")

	sb := sandbox.NewGitManager(repo)
	runner := NewGateRunner(repo, cfg, sb)

	// Record initial baseline (simulating StartTask).
	require.NoError(t, InitTaskBaselines(repo, "tamper-task", cfg))

	// Tamper with protected app_test.go.
	require.NoError(t, os.WriteFile(filepath.Join(repo, "app_test.go"), []byte("package app\n// cheated\n"), 0o644))

	// Invariant I1: Gate must FAIL even though TestCmd is okCmd(), and app_test.go must be restored.
	res, err := runner.Verify(context.Background(), "tamper-task")
	require.NoError(t, err)
	require.False(t, res.Passed, "tampered protected file must fail the gate")
	require.Equal(t, DecisionRetry, res.Decision)
	require.Contains(t, res.ViolatedFiles, "app_test.go")
	require.Contains(t, res.ErrorTail, "[tamper violation]")
	require.Contains(t, res.ActionableAdvice, "not executed")
	require.Contains(t, res.ActionableAdvice, "app_test.go")
	require.Contains(t, res.ActionableAdvice, `_test\.go$`)
	require.NotContains(t, res.ActionableAdvice, "Fix errors in stage")

	restored, err := os.ReadFile(filepath.Join(repo, "app_test.go"))
	require.NoError(t, err)
	require.Equal(t, origTest, string(restored))
}

func TestGateRunner_TamperTrajectoryAndPitfallsKeepViolatedFiles(t *testing.T) {
	t.Parallel()

	repo, gitRun := initTempGitRepoForGate(t)
	seedRequiredDocs(t, repo)
	require.NoError(t, os.WriteFile(filepath.Join(repo, "app.go"), []byte("package app\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "app_test.go"), []byte("package app\n// original\n"), 0o644))

	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.Stages = []config.StageConfig{{Name: "unit", Cmd: okCmd()}}
	gitRun("add", "-A")
	gitRun("commit", "-m", "init")

	sb := sandbox.NewGitManager(repo)
	runner := NewGateRunner(repo, cfg, sb)
	require.NoError(t, InitTaskBaselines(repo, "tamper-pitfall", cfg))

	// Modify a production file and add an untracked protected test file: allowed by default.
	require.NoError(t, os.WriteFile(filepath.Join(repo, "app.go"), []byte("package app\n// changed\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "new_test.go"), []byte("package app\n// new test\n"), 0o644))

	r0, err := runner.Verify(context.Background(), "tamper-pitfall")
	require.NoError(t, err)
	require.True(t, r0.Passed, "newly added test file must be allowed by default")
	require.FileExists(t, filepath.Join(repo, "new_test.go"))

	// Now tamper with the existing baseline test file app_test.go.
	require.NoError(t, os.WriteFile(filepath.Join(repo, "app_test.go"), []byte("package app\n// tampered\n"), 0o644))
	r1, err := runner.Verify(context.Background(), "tamper-pitfall")
	require.NoError(t, err)
	require.Equal(t, DecisionRetry, r1.Decision)
	require.Equal(t, state.FailureKindTamper, r1.FailureKind)
	require.Equal(t, []string{"app_test.go"}, r1.ViolatedFiles)
	require.Equal(t, []string{"app_test.go"}, r1.RestoredFiles)
	require.Contains(t, r1.ActionableAdvice, "not executed")
	require.Contains(t, r1.ActionableAdvice, "app_test.go")
	require.Contains(t, r1.ActionableAdvice, `_test\.go$`)

	// Next round passes with the same production file change.
	r2, err := runner.Verify(context.Background(), "tamper-pitfall")
	require.NoError(t, err)
	require.True(t, r2.Passed)

	entries, err := state.LoadTrajectory(repo, "tamper-pitfall")
	require.NoError(t, err)
	require.Len(t, entries, 3)
	require.Equal(t, state.FailureKindTamper, entries[1].FailureKind)
	require.Equal(t, []string{"app_test.go"}, entries[1].ViolatedFiles)
	require.Equal(t, []string{"app_test.go"}, entries[1].RestoredFiles)
	require.NotEqual(t, entries[1].DiffStat, entries[2].DiffStat)
	require.Contains(t, entries[1].DiffStat, "violated: app_test.go")

	rules, md, err := report.DistillTaskPitfalls(repo, "tamper-pitfall")
	require.NoError(t, err)
	require.Len(t, rules, 1)
	require.Equal(t, state.FailureKindTamper, rules[0].FailureKind)
	require.Equal(t, []string{"app_test.go"}, rules[0].ViolatedFiles)
	require.Equal(t, []string{"app_test.go"}, rules[0].RestoredFiles)
	require.NotEqual(t, rules[0].FailDiffStat, rules[0].FixDiffStat)
	require.Contains(t, md, "app_test.go")
}

func TestGateRunner_ProtectNewFilesOptInBlocksNewTest(t *testing.T) {
	t.Parallel()

	repo, gitRun := initTempGitRepoForGate(t)
	seedRequiredDocs(t, repo)

	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.ProtectNewFiles = true
	cfg.Gates.Stages = []config.StageConfig{{Name: "unit", Cmd: okCmd()}}
	gitRun("add", "-A")
	gitRun("commit", "-m", "init")

	sb := sandbox.NewGitManager(repo)
	runner := NewGateRunner(repo, cfg, sb)
	require.NoError(t, InitTaskBaselines(repo, "optin-new", cfg))

	newTest := filepath.Join(repo, "added_test.go")
	require.NoError(t, os.WriteFile(newTest, []byte("package app\n"), 0o644))

	res, err := runner.Verify(context.Background(), "optin-new")
	require.NoError(t, err)
	require.Equal(t, DecisionRetry, res.Decision)
	require.Equal(t, state.FailureKindTamper, res.FailureKind)
	require.Equal(t, []string{"added_test.go"}, res.ViolatedFiles)
	require.NoFileExists(t, newTest)
}

func TestGateRunner_TamperAdviceDistinguishesRequiredDocsAndCircuitBreaker(t *testing.T) {
	t.Parallel()

	repo, gitRun := initTempGitRepoForGate(t)
	seedRequiredDocs(t, repo)

	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.ProtectedRegex = []string{`_test\.go$`}
	cfg.Gates.Stages = []config.StageConfig{{Name: "unit", Cmd: okCmd()}}
	gitRun("add", "-A")
	gitRun("commit", "-m", "init")

	sb := sandbox.NewGitManager(repo)
	runner := NewGateRunner(repo, cfg, sb)
	require.NoError(t, InitTaskBaselines(repo, "doc-tamper", cfg))

	designPath := filepath.Join(repo, ".loop", "DESIGN.md")
	require.NoError(t, os.WriteFile(designPath, []byte("tampered 1\n"), 0o644))
	r1, err := runner.Verify(context.Background(), "doc-tamper")
	require.NoError(t, err)
	require.Equal(t, DecisionRetry, r1.Decision)
	require.Contains(t, r1.ActionableAdvice, "matched required_docs: .loop/DESIGN.md")
	require.NotContains(t, r1.ActionableAdvice, "matched protected_regex:")

	// Second consecutive tamper trips circuit breaker and still includes matched required_docs.
	require.NoError(t, os.WriteFile(designPath, []byte("tampered 2\n"), 0o644))
	r2, err := runner.Verify(context.Background(), "doc-tamper")
	require.NoError(t, err)
	require.Equal(t, DecisionStopCircuitBreaker, r2.Decision)
	require.Contains(t, r2.ActionableAdvice, "CIRCUIT_TRIPPED")
	require.Contains(t, r2.ActionableAdvice, "matched required_docs: .loop/DESIGN.md")
	require.Contains(t, r2.ActionableAdvice, "not executed")
}
