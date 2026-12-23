package gate

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/report"
	"github.com/artisticbones/workflows/pkg/sandbox"
	"github.com/artisticbones/workflows/pkg/state"
)

func verificationRepo(t *testing.T) (string, *config.Config) {
	t.Helper()
	repo, git := initTempGitRepoForGate(t)
	seedRequiredDocs(t, repo)
	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.Stages = nil
	cfg.Gates.TestCmd = okCmd()
	saveVerificationConfig(t, repo, cfg)
	git("add", "-A")
	git("commit", "-m", "init")
	return repo, cfg
}

func saveVerificationConfig(t *testing.T, repo string, cfg *config.Config) {
	t.Helper()
	raw, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.ConfigPath(repo), raw, 0644))
}

func TestUnknownTaskDoesNotMutateCheckout(t *testing.T) {
	t.Parallel()
	repo, cfg := verificationRepo(t)
	ctx := t.Context()
	sb := sandbox.NewGitManager(repo)
	before, err := sb.HeadCommit(ctx, repo)
	require.NoError(t, err)
	scratch := filepath.Join(repo, "scratch.txt")
	require.NoError(t, os.WriteFile(scratch, []byte("keep"), 0644))
	result, err := VerifyTask(ctx, repo, "typo", "")
	require.NoError(t, err)
	require.True(t, result.Passed)
	after, err := sb.HeadCommit(ctx, repo)
	require.NoError(t, err)
	require.Equal(t, before, after)

	cfg.CircuitBreaker.MaxRounds = 1
	saveVerificationConfig(t, repo, cfg)
	spec := filepath.Join(repo, ".loop", "SPEC.md")
	require.NoError(t, os.WriteFile(spec, []byte("in progress"), 0644))
	result, err = VerifyTask(ctx, repo, "typo", "")
	require.NoError(t, err)
	require.Equal(t, "tamper", result.FailureKind)
	require.FileExists(t, scratch)
	raw, err := os.ReadFile(spec)
	require.NoError(t, err)
	require.Equal(t, "in progress", string(raw))
}

func TestStartCapturesChangesCommittedBeforeFirstVerify(t *testing.T) {
	t.Parallel()
	repo, _ := verificationRepo(t)
	ctx := t.Context()
	dir, err := StartTask(ctx, repo, "before-verify")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "new.go"), []byte("package example\n//nolint\n"), 0644))
	for _, args := range [][]string{{"add", "new.go"}, {"commit", "-m", "agent"}} {
		out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
	}
	res, err := VerifyTask(ctx, repo, "before-verify", "")
	require.NoError(t, err)
	require.Equal(t, "astcheck", res.FailureKind)
}

func TestDoctorUsesConfiguredStages(t *testing.T) {
	t.Parallel()
	repo, cfg := verificationRepo(t)
	cfg.Gates.TestCmd = "absent-test-command"
	cfg.Gates.Stages = []config.StageConfig{{Name: "first", Cmd: "git --version"}}
	saveVerificationConfig(t, repo, cfg)
	require.True(t, RunDoctor(t.Context(), repo).Healthy())
	cfg.Gates.Stages = append(cfg.Gates.Stages, config.StageConfig{Name: "second", Cmd: "absent-test-command"})
	saveVerificationConfig(t, repo, cfg)
	rep := RunDoctor(t.Context(), repo)
	require.False(t, rep.Healthy())
	require.Contains(t, rep.TestCmdError, "second")
}

func TestDoctorReportsMissingDefaultAgentAsWarning(t *testing.T) {
	t.Parallel()
	repo, cfg := verificationRepo(t)
	cfg.Gates.Stages = []config.StageConfig{{Name: "unit", Cmd: "git --version"}}
	cfg.Agents.Default = "missing-cli-agent"
	cfg.Agents.Commands["missing-cli-agent"] = []string{"definitely-missing-looper-cli"}
	cfg.Agents.Commands["present-cli"] = []string{"git"}
	saveVerificationConfig(t, repo, cfg)

	rep := RunDoctor(t.Context(), repo)
	require.True(t, rep.Healthy(), "missing default CLI must warn without breaking doctor Healthy()")
	require.Equal(t, "missing-cli-agent", rep.AgentDefault)
	require.Equal(t, "definitely-missing-looper-cli", rep.AgentBinary)
	require.False(t, rep.AgentExecutable)
	require.NotEmpty(t, rep.AgentError)
	require.Contains(t, rep.AgentAlternatives, "present-cli")
}

func TestCleanupDoesNotMergeDirtyWorktreeOrLoseEvidence(t *testing.T) {
	t.Parallel()
	repo, _ := verificationRepo(t)
	ctx := t.Context()
	dir, err := StartTask(ctx, repo, "dirty")
	require.NoError(t, err)
	_, err = VerifyTask(ctx, repo, "dirty", "")
	require.NoError(t, err)
	before, err := sandbox.NewGitManager(repo).HeadCommit(ctx, repo)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "late.txt"), []byte("keep"), 0644))
	require.ErrorContains(t, CleanupTask(ctx, repo, "dirty", true, false), "uncommitted")
	require.FileExists(t, state.EvidencePath(dir, "dirty"))
	require.FileExists(t, filepath.Join(dir, "late.txt"))
	after, err := sandbox.NewGitManager(repo).HeadCommit(ctx, repo)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestLatestIncompleteRunDoesNotReturnStaleReport(t *testing.T) {
	t.Parallel()
	repo, _ := verificationRepo(t)
	ctx := t.Context()
	for _, verify := range []bool{true, false} {
		_, err := StartTask(ctx, repo, "reuse")
		require.NoError(t, err)
		if verify {
			_, err = VerifyTask(ctx, repo, "reuse", "")
			require.NoError(t, err)
		}
		require.NoError(t, CleanupTask(ctx, repo, "reuse", false, true))
	}
	_, err := GenerateTaskReport(ctx, repo, "reuse")
	require.ErrorContains(t, err, "no generated report")
}

func TestGenerateTaskReport_ErrorsWhenNoEvidenceOrArchiveExists(t *testing.T) {
	t.Parallel()
	repo, _ := verificationRepo(t)
	_, err := GenerateTaskReport(t.Context(), repo, "never-ran")
	require.Error(t, err)
	require.Contains(t, err.Error(), "never-ran")
	require.Contains(t, err.Error(), "looper run")
	require.NoFileExists(t, state.ReportPath(repo, "never-ran"))
}

func TestVerifyTask_RecordsRestoredFilesInResultHistoryAndReport(t *testing.T) {
	t.Parallel()
	repo, _ := verificationRepo(t)
	ctx := t.Context()

	wtPath, err := StartTask(ctx, repo, "tamper-restore")
	require.NoError(t, err)

	specPath := filepath.Join(wtPath, ".loop", "SPEC.md")
	origSpec, err := os.ReadFile(specPath)
	require.NoError(t, err)

	// First tamper -> RETRY, file auto-restored and recorded.
	require.NoError(t, os.WriteFile(specPath, []byte("tampered 1\n"), 0o644))
	r1, err := VerifyTask(ctx, repo, "tamper-restore", "")
	require.NoError(t, err)
	require.Equal(t, DecisionRetry, r1.Decision)
	require.Equal(t, "tamper", r1.FailureKind)
	require.Equal(t, []string{".loop/SPEC.md"}, r1.ViolatedFiles)
	require.Equal(t, []string{".loop/SPEC.md"}, r1.RestoredFiles)
	restoredAfter1, err := os.ReadFile(specPath)
	require.NoError(t, err)
	require.Equal(t, string(origSpec), string(restoredAfter1))

	// Second consecutive tamper -> STOP_CIRCUIT_BREAKER + REPORT.md generated with blocked status and restored file.
	require.NoError(t, os.WriteFile(specPath, []byte("tampered 2\n"), 0o644))
	r2, err := VerifyTask(ctx, repo, "tamper-restore", "")
	require.NoError(t, err)
	require.Equal(t, DecisionStopCircuitBreaker, r2.Decision)
	require.Equal(t, "tamper", r2.FailureKind)
	require.Equal(t, []string{".loop/SPEC.md"}, r2.ViolatedFiles)
	require.Equal(t, []string{".loop/SPEC.md"}, r2.RestoredFiles)

	ev, err := state.Load(wtPath, "tamper-restore")
	require.NoError(t, err)
	require.Len(t, ev.History, 2)
	require.Equal(t, []string{".loop/SPEC.md"}, ev.History[0].RestoredFiles)
	require.Equal(t, []string{".loop/SPEC.md"}, ev.History[1].RestoredFiles)

	rep, err := GenerateTaskReport(ctx, repo, "tamper-restore")
	require.NoError(t, err)
	require.Len(t, rep.Stages, 1)
	require.Equal(t, report.StageDisplayBlocked, rep.Stages[0].Status)
	require.Len(t, rep.Decisions, 1)
	require.Equal(t, "tamper", rep.Decisions[0].FailureKind)
	require.Equal(t, []string{".loop/SPEC.md"}, rep.Decisions[0].ViolatedFiles)
	require.Equal(t, []string{".loop/SPEC.md"}, rep.Decisions[0].RestoredFiles)
}

func TestMergeRequiresLatestPassingCommit(t *testing.T) {
	t.Parallel()
	repo, cfg := verificationRepo(t)
	ctx := t.Context()
	dir, err := StartTask(ctx, repo, "task")
	require.NoError(t, err)
	res, err := VerifyTask(ctx, repo, "task", "")
	require.NoError(t, err)
	require.True(t, res.Passed)
	require.NoError(t, CheckMergeReady(repo, "task"))
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "commit", "--allow-empty", "-m", "later").CombinedOutput()
	require.NoError(t, err, string(out))
	require.ErrorContains(t, CheckMergeReady(repo, "task"), "HEAD")
	res, err = VerifyTask(ctx, repo, "task", "")
	require.NoError(t, err)
	require.True(t, res.Passed)
	require.NoError(t, CheckMergeReady(repo, "task"))
	cfg.Gates.TestCmd = failCmd("failed")
	saveVerificationConfig(t, repo, cfg)
	res, err = VerifyTask(ctx, repo, "task", "unit")
	require.NoError(t, err)
	require.Equal(t, DecisionRetry, res.Decision)
	require.ErrorContains(t, CleanupTask(ctx, repo, "task", true, false), "unit=pending")
	ev, err := state.Load(dir, "task")
	require.NoError(t, err)
	require.Empty(t, ev.VerifiedCommit)
	md, err := os.ReadFile(state.ReportPath(dir, "task"))
	require.NoError(t, err)
	require.Contains(t, string(md), "`pending`")
}

func TestInvalidStagesCannotPass(t *testing.T) {
	for _, stages := range [][]config.StageConfig{
		{{Name: "a", Cmd: " ", AllowEmpty: true}},
		{{Name: "a", Cmd: okCmd()}, {Name: "a", Cmd: okCmd()}},
	} {
		cfg := config.DefaultConfig()
		cfg.Gates.Stages = stages
		_, err := NewGateRunner(t.TempDir(), cfg, nil).Verify(t.Context(), "task")
		require.ErrorContains(t, err, "invalid stage")
	}
}
