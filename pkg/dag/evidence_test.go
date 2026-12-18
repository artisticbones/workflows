package dag

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/gate"
	"github.com/artisticbones/workflows/pkg/state"
)

func evidenceRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	for _, name := range []string{"example.go", "example_test.go"} {
		require.NoError(t, os.WriteFile(filepath.Join(repo, name), []byte("package example\n"), 0644))
	}
	for _, args := range [][]string{{"init"}, {"config", "user.name", "Test User"}, {"config", "user.email", "test@example.invalid"}, {"config", "core.autocrlf", "false"}, {"add", "."}, {"commit", "-m", "base"}} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	return repo
}

func TestDAGRejectsWrongBaseBeforeAgent(t *testing.T) {
	t.Parallel()
	agent := &recordingAgent{}
	_, err := NewScheduler(Options{RootDir: evidenceRepo(t), AgentRunner: agent}).Run(t.Context(), &Blueprint{
		BaseBranch: "other-integration-branch", Nodes: []NodeSpec{{ID: "N", GateCmd: "echo ok"}},
	})
	require.ErrorContains(t, err, "base_branch")
	require.Zero(t, agent.calls)
}

func TestDAGRetainsDocumentProtectionAndStopsAfterTwoViolations(t *testing.T) {
	t.Parallel()
	repo := evidenceRepo(t)
	cfg := config.DefaultConfig()
	cfg.Gates.RequiredDocs = []string{"example.go", "absent.md"}
	agent := &recordingAgent{write: func(dir string) error {
		return os.WriteFile(filepath.Join(dir, "example.go"), []byte("package example\n// changed\n"), 0644)
	}}
	_, err := NewScheduler(Options{RootDir: repo, Config: cfg, AgentRunner: agent}).Run(t.Context(), &Blueprint{
		Nodes: []NodeSpec{{ID: "docs", GateCmd: "echo ok"}},
	})
	require.ErrorContains(t, err, "circuit breaker tripped")
	require.Equal(t, 2, agent.calls)
	_, ev := archivedNode(t, repo, "docs")
	require.Len(t, ev.History, 2)
	require.Equal(t, "STOP_CIRCUIT_BREAKER", ev.History[1].Decision)
	require.Equal(t, 2, ev.History[1].BreakerState.ConsecutiveTamperCount)
	require.Equal(t, []string{"example.go", "absent.md"}, cfg.Gates.RequiredDocs)
}

func TestDAGRejectsMissingCommandBeforeDispatch(t *testing.T) {
	agent := &recordingAgent{}
	_, err := NewScheduler(Options{RootDir: t.TempDir(), AgentRunner: agent}).Run(t.Context(), &Blueprint{
		Nodes: []NodeSpec{{ID: "first", GateCmd: "echo ok"}, {ID: "blank", GateCmd: " ", AllowEmpty: true}},
	})
	require.ErrorContains(t, err, "gate_cmd")
	require.Zero(t, agent.calls)
}

func TestDAGScansCommittedAgentChanges(t *testing.T) {
	t.Parallel()
	repo := evidenceRepo(t)
	agent := &recordingAgent{write: func(dir string) error {
		if err := os.WriteFile(filepath.Join(dir, "example.go"), []byte("package example\n//nolint\n"), 0644); err != nil {
			return err
		}
		return exec.CommandContext(t.Context(), "git", "-C", dir, "commit", "-am", "agent", "--allow-empty").Run()
	}}
	_, err := NewScheduler(Options{RootDir: repo, AgentRunner: agent}).Run(t.Context(), &Blueprint{
		Nodes: []NodeSpec{{ID: "commit", GateCmd: "echo ok"}},
	})
	require.Error(t, err)
	_, ev := archivedNode(t, repo, "commit")
	require.NotEmpty(t, ev.History)
	require.Equal(t, "astcheck", ev.History[0].FailureKind)
	require.Equal(t, []string{"example.go"}, ev.History[0].TouchedFiles)
}

func TestArchiveIncludesViolationsBeforeCleanRetry(t *testing.T) {
	t.Parallel()
	repo := evidenceRepo(t)
	bp := &Blueprint{Name: "chaos", Nodes: []NodeSpec{{ID: "chaos", WriteSet: []string{"example.go"}, GateCmd: "echo ok"}}}
	var logs bytes.Buffer
	agent := &recordingAgent{}
	agent.write = func(dir string) error {
		switch agent.calls {
		case 1:
			return os.WriteFile(filepath.Join(dir, "example_test.go"), []byte("package example\n// tamper\n"), 0644)
		case 2:
			return os.WriteFile(filepath.Join(dir, "example.go"), []byte("package example\n//nolint\n"), 0644)
		default:
			return os.WriteFile(filepath.Join(dir, "example.go"), []byte("package example\n"), 0644)
		}
	}
	scheduler := NewScheduler(Options{RootDir: repo, AgentRunner: agent, AgentName: "fixture", Logger: log.NewLogfmtLogger(log.NewSyncWriter(&logs))})
	_, err := scheduler.Run(t.Context(), bp)
	require.NoError(t, err)
	dir, ev := archivedNode(t, repo, "chaos")
	require.Len(t, ev.History, 3)
	require.Equal(t, "tamper", ev.History[0].FailureKind)
	require.Equal(t, []string{"example_test.go"}, ev.History[0].ViolatedFiles)
	require.Equal(t, 1, ev.History[0].BreakerState.ConsecutiveTamperCount)
	require.Equal(t, "astcheck", ev.History[1].FailureKind)
	require.NotEmpty(t, ev.History[1].BreakerState.LastErrorFingerprint)
	require.True(t, ev.History[2].Passed)
	require.Zero(t, ev.History[2].BreakerState.ConsecutiveSameError)
	require.Equal(t, 3, ev.Execution.Attempts)
	require.Empty(t, ev.Execution.ChangedFiles)
	require.Equal(t, "chaos", ev.Execution.Blueprint)
	require.Contains(t, logs.String(), "NOLINT_DIRECTIVE")
	require.Contains(t, logs.String(), "retrying agent")
	require.Contains(t, logs.String(), "changed_files=0")
	require.NotContains(t, logs.String(), "agent attempt 1")
	md, err := os.ReadFile(filepath.Join(dir, "REPORT.md"))
	require.NoError(t, err)
	require.Contains(t, string(md), "tamper")
	require.Contains(t, string(md), "example_test.go")
	require.Contains(t, string(md), "astcheck")
	_, err = scheduler.Run(t.Context(), bp)
	require.NoError(t, err)
	second, fresh := archivedNode(t, repo, "chaos")
	require.NotEqual(t, dir, second)
	require.Len(t, fresh.History, 1)
	require.FileExists(t, filepath.Join(dir, "prompt_3.md"))
	require.NoFileExists(t, filepath.Join(second, "prompt_3.md"))
}

func TestArchiveBeforeFirstGate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure error
	}{
		{"canceled", context.Canceled}, {"timeout", context.DeadlineExceeded}, {"failed", errors.New("fixture failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := evidenceRepo(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			agent := &recordingAgent{write: func(dir string) error {
				if tc.failure == context.Canceled {
					cancel()
				}
				return tc.failure
			}}
			_, err := NewScheduler(Options{RootDir: repo, AgentRunner: agent}).Run(ctx, &Blueprint{Nodes: []NodeSpec{{ID: "early", GateCmd: "echo ok"}}})
			require.ErrorIs(t, err, tc.failure)
			dir, ev := archivedNode(t, repo, "early")
			require.FileExists(t, filepath.Join(dir, "prompt_1.md"))
			require.Empty(t, ev.History)
			require.Equal(t, tc.name, ev.Execution.Status)
			require.Equal(t, "agent", ev.Execution.FailurePhase)
			require.Equal(t, 1, ev.Execution.Attempts)
			rep, err := gate.GenerateTaskReport(t.Context(), repo, "dag-early")
			require.NoError(t, err)
			require.Zero(t, rep.CompletionRate)
		})
	}
}

func TestArchiveFailureLeavesWorktreeIntact(t *testing.T) {
	t.Parallel()
	repo := evidenceRepo(t)
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".loop", "state"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".loop", "state", "dag-blocked"), []byte("conflict"), 0644))
	agent := &recordingAgent{write: func(dir string) error {
		return os.WriteFile(filepath.Join(dir, "new.txt"), []byte("pending"), 0644)
	}}
	_, err := NewScheduler(Options{RootDir: repo, AgentRunner: agent}).Run(t.Context(), &Blueprint{Nodes: []NodeSpec{{ID: "blocked", GateCmd: "echo ok"}}})
	require.ErrorContains(t, err, "archive evidence")
	dir := filepath.Join(repo, ".loop", "worktrees", "dag-blocked")
	require.FileExists(t, state.EvidencePath(dir, "dag-blocked"))
	require.FileExists(t, filepath.Join(dir, "new.txt"))
	require.NoFileExists(t, filepath.Join(repo, "new.txt"))
}

func TestDAGEnforcesDeclaredWriteSet(t *testing.T) {
	t.Parallel()
	repo := evidenceRepo(t)
	agent := &recordingAgent{}
	agent.write = func(dir string) error {
		if agent.calls == 1 {
			return os.WriteFile(filepath.Join(dir, "outside.txt"), []byte("out of scope\n"), 0o644)
		}
		if err := os.Remove(filepath.Join(dir, "outside.txt")); err != nil && !os.IsNotExist(err) {
			return err
		}
		return os.WriteFile(filepath.Join(dir, "example.go"), []byte("package example\n// scoped\n"), 0o644)
	}
	_, err := NewScheduler(Options{RootDir: repo, AgentRunner: agent}).Run(t.Context(), &Blueprint{
		Nodes: []NodeSpec{{ID: "scoped", WriteSet: []string{"example.go"}, GateCmd: "echo ok"}},
	})
	require.NoError(t, err)
	require.Equal(t, 2, agent.calls)
	_, ev := archivedNode(t, repo, "scoped")
	require.Len(t, ev.History, 2)
	require.Equal(t, "write_set", ev.History[0].FailureKind)
	require.True(t, ev.History[1].Passed)
}
