package dag

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/gate"
	"github.com/artisticbones/workflows/pkg/state"
)

func TestLoadBlueprint_ExampleFile(t *testing.T) {
	t.Parallel()

	bp, err := LoadBlueprint(filepath.Join("..", "..", "examples", "BLUEPRINT.yaml"))
	require.NoError(t, err)
	require.Equal(t, "1", bp.Version)
	require.Equal(t, "rate-limiter-module", bp.Name)
	require.Equal(t, 3, bp.EffectiveMaxConcurrency())
	require.Len(t, bp.Nodes, 4)

	order, err := TopoSort(bp)
	require.NoError(t, err)
	require.Len(t, order, 4)
	// N4_LIMITER_CORE depends on N1_REDIS_STORE and N2_RULE_PARSER so it must come after both.
	pos := make(map[string]int, len(order))
	for i, n := range order {
		pos[n.ID] = i
	}
	require.Less(t, pos["N1_REDIS_STORE"], pos["N4_LIMITER_CORE"])
	require.Less(t, pos["N2_RULE_PARSER"], pos["N4_LIMITER_CORE"])
}

func TestWriteSetsOverlap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		a    []string
		b    []string
		want bool
	}{
		{
			name: "disjoint sibling directories",
			a:    []string{"pkg/store/redis/"},
			b:    []string{"pkg/rule/"},
			want: false,
		},
		{
			name: "similar directory prefix names do not falsely collide",
			a:    []string{"pkg/rule/"},
			b:    []string{"pkg/rules/validator.go"},
			want: false,
		},
		{
			name: "directory prefix overlaps nested file",
			a:    []string{"pkg/rule/"},
			b:    []string{"pkg/rule/validator.go", "pkg/rule/validator_test.go"},
			want: true,
		},
		{
			name: "exact file match overlaps",
			a:    []string{"./pkg/dag/scheduler.go"},
			b:    []string{"pkg/dag/scheduler.go"},
			want: true,
		},
		{
			name: "root dot overlaps any non-empty write set",
			a:    []string{"."},
			b:    []string{"pkg/limiter/core.go"},
			want: true,
		},
		{
			name: "empty write set is disjoint",
			a:    nil,
			b:    []string{"pkg/limiter/"},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, WriteSetsOverlap(tt.a, tt.b))
			require.Equal(t, tt.want, WriteSetsOverlap(tt.b, tt.a), "overlap must be symmetric")
		})
	}
}

func TestTopoSort_CycleDetection(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		bp          *Blueprint
		wantCycle   bool
		wantErrText string
	}{
		{
			name: "self-loop returns ErrCycleDetected",
			bp: &Blueprint{
				Name: "self-loop",
				Nodes: []NodeSpec{
					{ID: "A", DependsOn: []string{"A"}},
				},
			},
			wantCycle: true,
		},
		{
			name: "two-node cycle returns ErrCycleDetected",
			bp: &Blueprint{
				Name: "two-cycle",
				Nodes: []NodeSpec{
					{ID: "A", DependsOn: []string{"B"}},
					{ID: "B", DependsOn: []string{"A"}},
				},
			},
			wantCycle: true,
		},
		{
			name: "three-node cycle with acyclic prefix returns ErrCycleDetected",
			bp: &Blueprint{
				Name: "three-cycle",
				Nodes: []NodeSpec{
					{ID: "ROOT"},
					{ID: "A", DependsOn: []string{"ROOT", "C"}},
					{ID: "B", DependsOn: []string{"A"}},
					{ID: "C", DependsOn: []string{"B"}},
				},
			},
			wantCycle: true,
		},
		{
			name: "unknown dependency returns validation error",
			bp: &Blueprint{
				Name: "missing-dep",
				Nodes: []NodeSpec{
					{ID: "A", DependsOn: []string{"MISSING"}},
				},
			},
			wantErrText: "unknown node",
		},
		{
			name: "valid diamond DAG sorts cleanly",
			bp: &Blueprint{
				Name: "diamond",
				Nodes: []NodeSpec{
					{ID: "D", DependsOn: []string{"B", "C"}},
					{ID: "B", DependsOn: []string{"A"}},
					{ID: "C", DependsOn: []string{"A"}},
					{ID: "A"},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			order, err := TopoSort(tt.bp)
			if tt.wantCycle {
				require.Error(t, err)
				require.True(t, errors.Is(err, ErrCycleDetected), "expected ErrCycleDetected, got %v", err)
				return
			}
			if tt.wantErrText != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.wantErrText)
				return
			}
			require.NoError(t, err)
			require.Len(t, order, len(tt.bp.Nodes))
		})
	}
}

func TestScheduler_DisjointConcurrencyAndPrefixSerialization(t *testing.T) {
	t.Parallel()

	bp, err := LoadBlueprint(filepath.Join("..", "..", "examples", "BLUEPRINT.yaml"))
	require.NoError(t, err)

	var (
		mu              sync.Mutex
		active          = make(map[string]NodeSpec)
		completed       = make(map[string]bool)
		n1AndN2Overlap  bool
		n2AndN3Conflict bool
		n4DepsSatisfied bool
	)

	// Rendezvous barrier so N1 and N2 deterministically prove concurrent execution.
	n1Ready := make(chan struct{})
	n2Ready := make(chan struct{})

	scheduler := NewScheduler(Options{
		MaxConcurrency: 3,
		Runner: func(ctx context.Context, node NodeSpec) (string, error) {
			mu.Lock()
			// Assert Invariant I2 against every currently running peer.
			for _, peer := range active {
				if WriteSetsOverlap(node.WriteSet, peer.WriteSet) {
					n2AndN3Conflict = true
				}
			}
			if node.ID == "N4_LIMITER_CORE" {
				n4DepsSatisfied = completed["N1_REDIS_STORE"] && completed["N2_RULE_PARSER"]
			}
			active[node.ID] = node
			if _, ok1 := active["N1_REDIS_STORE"]; ok1 {
				if _, ok2 := active["N2_RULE_PARSER"]; ok2 {
					n1AndN2Overlap = true
				}
			}
			mu.Unlock()

			switch node.ID {
			case "N1_REDIS_STORE":
				close(n1Ready)
				select {
				case <-n2Ready:
				case <-time.After(2 * time.Second):
				}
			case "N2_RULE_PARSER":
				close(n2Ready)
				select {
				case <-n1Ready:
				case <-time.After(2 * time.Second):
				}
			default:
				time.Sleep(15 * time.Millisecond)
			}

			mu.Lock()
			if _, ok1 := active["N1_REDIS_STORE"]; ok1 {
				if _, ok2 := active["N2_RULE_PARSER"]; ok2 {
					n1AndN2Overlap = true
				}
			}
			delete(active, node.ID)
			completed[node.ID] = true
			mu.Unlock()
			return "ok", nil
		},
	})

	res, err := scheduler.Run(context.Background(), bp)
	require.NoError(t, err)
	require.Len(t, res.Nodes, 4)
	require.False(t, n2AndN3Conflict, "Invariant I2 violated: overlapping write_set nodes ran concurrently")
	require.True(t, n1AndN2Overlap, "disjoint nodes N1 and N2 should execute concurrently")
	require.True(t, n4DepsSatisfied, "N4 must only start after N1 and N2 complete")
	require.GreaterOrEqual(t, res.MaxObservedConcurrency, 2)
}

func TestScheduler_WorktreeExecutionAndAutoMerge(t *testing.T) {
	t.Parallel()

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
		require.NoError(t, err, string(out))
	}
	gitRun("init")
	gitRun("config", "user.email", "test@example.com")
	gitRun("config", "user.name", "Test User")
	gitRun("config", "core.autocrlf", "false")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "README.md"), []byte("# dag repo\n"), 0o644))
	gitRun("add", "-A")
	gitRun("commit", "-m", "initial commit")

	var cmdA, cmdB, cmdC string
	if runtime.GOOS == "windows" {
		cmdA = "mkdir pkg\\a && echo a > pkg\\a\\a.txt"
		cmdB = "mkdir pkg\\b && echo b > pkg\\b\\b.txt"
		cmdC = "dir pkg\\a\\a.txt >nul && dir pkg\\b\\b.txt >nul && mkdir pkg\\c && echo c > pkg\\c\\c.txt"
	} else {
		cmdA = "mkdir -p pkg/a && echo a > pkg/a/a.txt"
		cmdB = "mkdir -p pkg/b && echo b > pkg/b/b.txt"
		cmdC = "test -f pkg/a/a.txt && test -f pkg/b/b.txt && mkdir -p pkg/c && echo c > pkg/c/c.txt"
	}

	bp := &Blueprint{
		Version:        "1",
		Name:           "worktree-dag",
		MaxConcurrency: 2,
		Nodes: []NodeSpec{
			{ID: "N1_A", WriteSet: []string{"pkg/a/"}, GateCmd: cmdA},
			{ID: "N2_B", WriteSet: []string{"pkg/b/"}, GateCmd: cmdB},
			{ID: "N3_C", DependsOn: []string{"N1_A", "N2_B"}, WriteSet: []string{"pkg/c/"}, GateCmd: cmdC},
		},
	}

	scheduler := NewScheduler(Options{RootDir: repo})
	res, err := scheduler.Run(context.Background(), bp)
	require.NoError(t, err)
	require.Len(t, res.Nodes, 3)

	require.FileExists(t, filepath.Join(repo, "pkg", "a", "a.txt"))
	require.FileExists(t, filepath.Join(repo, "pkg", "b", "b.txt"))
	require.FileExists(t, filepath.Join(repo, "pkg", "c", "c.txt"))
	for _, node := range bp.Nodes {
		_, ev := archivedNode(t, repo, node.ID)
		require.Equal(t, "gate_passed", ev.Execution.Status)
		require.Len(t, ev.Execution.ChangedFiles, 1)
		require.Zero(t, ev.Execution.Attempts)
	}
	for _, args := range [][]string{{"status", "--porcelain"}, {"ls-files", ".loop/state"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		require.NoError(t, err)
		require.Empty(t, string(out))
	}
}

func archivedNode(t *testing.T, repo, node string) (string, *state.Evidence) {
	t.Helper()
	task := "dag-" + node
	dir, err := state.LatestArchive(repo, task)
	require.NoError(t, err)
	require.NotEmpty(t, dir)
	require.FileExists(t, filepath.Join(dir, "cleanup.json"))
	require.FileExists(t, filepath.Join(dir, "REPORT.md"))
	require.NoDirExists(t, filepath.Join(repo, ".loop", "worktrees", task))
	raw, err := os.ReadFile(filepath.Join(dir, "evidence.json"))
	require.NoError(t, err)
	var ev state.Evidence
	require.NoError(t, json.Unmarshal(raw, &ev))
	require.NotNil(t, ev.Execution)
	require.Equal(t, task, ev.TaskName)
	return dir, &ev
}

type recordingAgent struct {
	calls  int
	prompt string
	write  func(string) error
}

func (a *recordingAgent) Execute(_ context.Context, _, workDir, promptFile string) (string, error) {
	raw, err := os.ReadFile(promptFile)
	if err != nil {
		return "", err
	}
	a.calls++
	a.prompt = string(raw)
	if a.write != nil {
		if err := a.write(workDir); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("agent attempt %d", a.calls), nil
}

func TestScheduler_AgentLoopUsesUnifiedGate(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), "git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	gitRun("init")
	gitRun("config", "user.email", "test@example.com")
	gitRun("config", "user.name", "Test User")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "README.md"), []byte("# agent dag\n"), 0o644))
	gitRun("add", "-A")
	gitRun("commit", "-m", "initial commit")
	// Simulate an interrupted run leaving only the node branch behind.
	gitRun("branch", "loop/dag-N1_AGENT", "HEAD")

	gateCmd := "if exist fixed.txt (exit /b 0) else (exit /b 1)"
	if runtime.GOOS != "windows" {
		gateCmd = "if [ -f fixed.txt ]; then exit 0; else exit 1; fi"
	}
	agent := &recordingAgent{write: func(workDir string) error {
		return os.WriteFile(filepath.Join(workDir, "fixed.txt"), []byte("fixed\n"), 0o644)
	}}
	result, err := NewScheduler(Options{
		RootDir:     repo,
		Config:      config.DefaultConfig(),
		AgentName:   "test-agent",
		AgentRunner: agent,
	}).Run(context.Background(), &Blueprint{
		Version: "1",
		Name:    "agent-dag",
		Nodes: []NodeSpec{{
			ID:          "N1_AGENT",
			Description: "create the fixed marker",
			WriteSet:    []string{"fixed.txt"},
			GateCmd:     gateCmd,
		}},
	})
	require.NoError(t, err)
	require.Len(t, result.Nodes, 1)
	require.Equal(t, 1, agent.calls)
	require.Contains(t, agent.prompt, "create the fixed marker")
	require.Contains(t, agent.prompt, "fixed.txt")
	require.Contains(t, agent.prompt, gateCmd)
	require.FileExists(t, filepath.Join(repo, "fixed.txt"))
	dir, ev := archivedNode(t, repo, "N1_AGENT")
	for _, file := range []string{"trajectory.jsonl", "ast_signatures.json", "protected_hashes.json", "prompt_1.md"} {
		require.FileExists(t, filepath.Join(dir, file))
	}
	require.Equal(t, []string{"fixed.txt"}, ev.Execution.ChangedFiles)
	require.Equal(t, 1, ev.Execution.Attempts)
	rep, err := gate.GenerateTaskReport(t.Context(), repo, "dag-N1_AGENT")
	require.NoError(t, err)
	require.Equal(t, 100, rep.CompletionRate)
	require.Equal(t, filepath.Join(dir, "REPORT.md"), rep.ReportFile)
}

func TestScheduler_CircuitBreakerTripsAfterRepeatedGateFailures(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), "git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	gitRun("init")
	gitRun("config", "user.email", "test@example.com")
	gitRun("config", "user.name", "Test User")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "README.md"), []byte("# breaker dag\n"), 0o644))
	gitRun("add", "-A")
	gitRun("commit", "-m", "initial commit")

	gateCmd := "echo repeated-error & exit /b 1"
	if runtime.GOOS != "windows" {
		gateCmd = "echo repeated-error; exit 1"
	}
	agent := &recordingAgent{write: func(dir string) error {
		return os.WriteFile(filepath.Join(dir, "README.md"), []byte("working"), 0644)
	}}
	_, err := NewScheduler(Options{
		RootDir:     repo,
		Config:      config.DefaultConfig(),
		AgentName:   "test-agent",
		AgentRunner: agent,
	}).Run(context.Background(), &Blueprint{
		Version: "1",
		Name:    "breaker-dag",
		Nodes: []NodeSpec{{
			ID:      "N1_BREAKER",
			GateCmd: gateCmd,
		}},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "circuit breaker tripped")
	require.Equal(t, 3, agent.calls)
	_, ev := archivedNode(t, repo, "N1_BREAKER")
	require.Equal(t, "failed", ev.Execution.Status)
	require.True(t, ev.BreakerState.Tripped)
	require.Len(t, ev.History, 3)
	require.Equal(t, "STOP_CIRCUIT_BREAKER", ev.History[2].Decision)
	for i, h := range ev.History {
		require.Equal(t, "command", h.FailureKind)
		require.NotNil(t, h.BreakerState)
		require.Equal(t, i+1, h.BreakerState.ConsecutiveSameError)
	}
}

func TestScheduler_FailFastFalseSkipsDependentsAndCompletesIndependent(t *testing.T) {
	t.Parallel()

	bp := &Blueprint{
		Version:        "1",
		Name:           "no-fail-fast",
		MaxConcurrency: 2,
		Nodes: []NodeSpec{
			{ID: "B1_FAIL", WriteSet: []string{"b1/"}},
			{ID: "B2_DEP", DependsOn: []string{"B1_FAIL"}, WriteSet: []string{"b2/"}},
			{ID: "B3_OK", WriteSet: []string{"b3/"}},
		},
	}
	failFast := false
	res, err := NewScheduler(Options{
		FailFast: &failFast,
		Runner: func(_ context.Context, node NodeSpec) (string, error) {
			if node.ID == "B1_FAIL" {
				return "", fmt.Errorf("boom")
			}
			time.Sleep(20 * time.Millisecond)
			return "ok", nil
		},
	}).Run(context.Background(), bp)
	require.Error(t, err)
	require.Contains(t, err.Error(), "B1_FAIL")

	byID := make(map[string]NodeResult, len(res.Nodes))
	for _, n := range res.Nodes {
		byID[n.ID] = n
	}
	require.ErrorContains(t, byID["B1_FAIL"].Err, "boom")
	require.ErrorContains(t, byID["B2_DEP"].Err, "skipped")
	require.NoError(t, byID["B3_OK"].Err)
	require.Equal(t, "ok", byID["B3_OK"].Output)
}

func TestScheduler_FailedNodeSavesBackupPatchAndCleansWorktree(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), "git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	gitRun("init")
	gitRun("config", "user.email", "test@example.com")
	gitRun("config", "user.name", "Test User")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "README.md"), []byte("# patch dag\n"), 0o644))
	gitRun("add", "-A")
	gitRun("commit", "-m", "initial commit")

	gateCmd := "echo fail & exit /b 1"
	if runtime.GOOS != "windows" {
		gateCmd = "echo fail; exit 1"
	}
	agent := &recordingAgent{write: func(dir string) error {
		return os.WriteFile(filepath.Join(dir, "wip.go"), []byte("package wip\nfunc Keep() {}\n"), 0o644)
	}}
	_, err := NewScheduler(Options{
		RootDir:     repo,
		Config:      config.DefaultConfig(),
		AgentName:   "test-agent",
		AgentRunner: agent,
	}).Run(context.Background(), &Blueprint{
		Version: "1",
		Name:    "patch-dag",
		Nodes: []NodeSpec{{
			ID:       "N1_PATCH",
			WriteSet: []string{"wip.go"},
			GateCmd:  gateCmd,
		}},
	})
	require.Error(t, err)
	dir, _ := archivedNode(t, repo, "N1_PATCH")
	patchBytes, readErr := os.ReadFile(filepath.Join(dir, "changes.patch"))
	require.NoError(t, readErr)
	require.Contains(t, string(patchBytes), "wip.go")
	require.Contains(t, string(patchBytes), "func Keep() {}")
}

func TestScheduler_EmptyTestsHintUsesAllowEmptyTests(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), "git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	gitRun("init")
	gitRun("config", "user.email", "test@example.com")
	gitRun("config", "user.name", "Test User")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "README.md"), []byte("# empty hint\n"), 0o644))
	gitRun("add", "-A")
	gitRun("commit", "-m", "initial commit")

	gateCmd := "echo [no test files]"
	_, err := NewScheduler(Options{
		RootDir: repo,
		Config:  config.DefaultConfig(),
	}).Run(context.Background(), &Blueprint{
		Version: "1",
		Name:    "empty-hint",
		Nodes: []NodeSpec{{
			ID:      "N1_EMPTY",
			GateCmd: gateCmd,
		}},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "allow_empty_tests: true")
}

func TestScheduler_ProtectNewFilesDeadlockPreflight(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "pkg", "fresh"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "pkg", "fresh", "code.go"), []byte("package fresh\n"), 0o644))
	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), "git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	gitRun("init")
	gitRun("config", "user.email", "test@example.com")
	gitRun("config", "user.name", "Test User")
	gitRun("add", "-A")
	gitRun("commit", "-m", "initial commit")

	cfg := config.DefaultConfig()
	cfg.Gates.ProtectNewFiles = true
	agent := &recordingAgent{}
	_, err := NewScheduler(Options{
		RootDir:     repo,
		Config:      cfg,
		AgentName:   "test-agent",
		AgentRunner: agent,
	}).Run(context.Background(), &Blueprint{
		Version: "1",
		Name:    "deadlock-dag",
		Nodes: []NodeSpec{{
			ID:       "N1_FRESH",
			WriteSet: []string{"pkg/fresh/", ".loop/SPEC.md"},
			GateCmd:  "go test ./pkg/fresh/...",
		}},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "config conflict")
	require.Equal(t, 0, agent.calls, "agent must not start on deadlocked config")

	// Non-test gate_cmd and non-test protected_regex must not trigger a false deadlock.
	cfgNonTest := config.DefaultConfig()
	cfgNonTest.Gates.ProtectNewFiles = true
	cfgNonTest.Gates.ProtectedRegex = []string{`\.lock$`}
	require.NoError(t, checkProtectedNewTestDeadlock(repo, NodeSpec{
		ID:       "N2_LOCK",
		WriteSet: []string{"pkg/fresh/"},
		GateCmd:  "go test ./pkg/fresh/...",
	}, cfgNonTest))
	require.NoError(t, checkProtectedNewTestDeadlock(repo, NodeSpec{
		ID:       "N3_BUILD",
		WriteSet: []string{"pkg/fresh/"},
		GateCmd:  "go build ./pkg/fresh/...",
	}, cfg))
}
