package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/dag"
	"github.com/artisticbones/workflows/pkg/state"
)

func makeTempWritable(parent string) {
	// Best-effort chmod so t.TempDir cleanup can remove read-only git objects on Windows.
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
}

func TestBlueprintCmd_LifecycleWithCustomStateDir(t *testing.T) {
	parent := t.TempDir()
	t.Cleanup(func() { makeTempWritable(parent) })
	repo := filepath.Join(parent, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))

	gitRun := func(args ...string) {
		t.Helper()
		c := exec.CommandContext(context.Background(), "git", args...)
		c.Dir = repo
		out, err := c.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	gitRun("init")
	gitRun("config", "user.email", "test@example.com")
	gitRun("config", "user.name", "Test User")
	gitRun("config", "core.autocrlf", "false")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".loop"), 0o755))
	cfg := config.DefaultConfig()
	cfg.Agents.Default = "test-agent"
	if runtime.GOOS == "windows" {
		cfg.Agents.Commands["test-agent"] = []string{"cmd", "/C", "exit", "/B", "0"}
	} else {
		cfg.Agents.Commands["test-agent"] = []string{"sh", "-c", "exit 0"}
	}
	rawCfg, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.ConfigPath(repo), rawCfg, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "README.md"), []byte("# bp lifecycle\n"), 0o644))
	gitRun("add", "-A")
	gitRun("commit", "-m", "init")

	stateDir := filepath.Join(parent, "bp-states")
	bpFile := filepath.Join(repo, "BLUEPRINT.yaml")

	origTargetDir := targetDir
	origInitTmpl := bpInitTemplate
	origInitName := bpInitName
	origInitLang := bpInitLang
	origInitForce := bpInitForce
	origRunAgent := bpRunAgent
	origRunPolicy := bpRunMergePolicy
	origRunStateDir := bpRunStateDir
	origStatusStateDir := bpStatusStateDir
	origStatusJSON := bpStatusJSON
	origCleanupStateDir := bpCleanupStateDir
	origCleanupMerge := bpCleanupMerge
	origCleanupForce := bpCleanupForce
	t.Cleanup(func() {
		targetDir = origTargetDir
		bpInitTemplate = origInitTmpl
		bpInitName = origInitName
		bpInitLang = origInitLang
		bpInitForce = origInitForce
		bpRunAgent = origRunAgent
		bpRunMergePolicy = origRunPolicy
		bpRunStateDir = origRunStateDir
		bpStatusStateDir = origStatusStateDir
		bpStatusJSON = origStatusJSON
		bpCleanupStateDir = origCleanupStateDir
		bpCleanupMerge = origCleanupMerge
		bpCleanupForce = origCleanupForce
	})

	targetDir = repo
	bpInitTemplate = dag.TemplateSingleStage
	bpInitName = "lifecycle-bp"
	bpInitLang = "go"
	bpInitForce = true
	require.NoError(t, blueprintInitCmd.RunE(blueprintInitCmd, []string{bpFile}))
	require.FileExists(t, bpFile)

	// Replace gate command with deterministic file creation inside pkg/.
	var gateCmd string
	if runtime.GOOS == "windows" {
		gateCmd = "mkdir pkg\\ok && echo pass > pkg\\ok\\done.txt"
	} else {
		gateCmd = "mkdir -p pkg/ok && echo pass > pkg/ok/done.txt"
	}
	bp, err := dag.LoadBlueprint(bpFile)
	require.NoError(t, err)
	bp.LintCmd = ""
	bp.Nodes[0].GateCmd = gateCmd
	bp.Nodes[0].AllowEmptyTests = true
	bp.Nodes[0].VerifyFirst = false
	rawBP, err := yaml.Marshal(bp)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(bpFile, rawBP, 0o644))

	require.NoError(t, blueprintValidateCmd.RunE(blueprintValidateCmd, []string{bpFile}))
	require.NoError(t, blueprintPlanCmd.RunE(blueprintPlanCmd, []string{bpFile}))

	bpRunAgent = "test-agent"
	bpRunMergePolicy = dag.MergePolicyManual
	bpRunStateDir = stateDir
	var logs bytes.Buffer
	blueprintRunCmd.SetContext(context.Background())
	blueprintRunCmd.SetErr(&logs)
	t.Cleanup(func() { blueprintRunCmd.SetErr(nil) })
	require.NoError(t, blueprintRunCmd.RunE(blueprintRunCmd, []string{bpFile}))

	// Manual merge policy must NOT alter the main checkout before cleanup --merge.
	require.NoFileExists(t, filepath.Join(repo, "pkg", "ok", "done.txt"))

	bpStatusStateDir = stateDir
	bpStatusJSON = false
	require.NoError(t, blueprintStatusCmd.RunE(blueprintStatusCmd, []string{"lifecycle-bp"}))
	st, err := dag.LoadRunState(repo, stateDir, "lifecycle-bp")
	require.NoError(t, err)
	require.Equal(t, dag.BlueprintStatusPassed, st.Status)

	bpCleanupStateDir = stateDir
	bpCleanupMerge = true
	bpCleanupForce = false
	require.NoError(t, blueprintCleanupCmd.RunE(blueprintCleanupCmd, []string{"lifecycle-bp"}))
	require.FileExists(t, filepath.Join(repo, "pkg", "ok", "done.txt"))

	stAfter, err := dag.LoadRunState(repo, stateDir, "lifecycle-bp")
	require.NoError(t, err)
	require.Equal(t, dag.BlueprintStatusMerged, stAfter.Status)
}

func TestBlueprintCmd_ResumeSkipsPassedAndResumesPausedNode(t *testing.T) {
	parent := t.TempDir()
	t.Cleanup(func() { makeTempWritable(parent) })
	repo := filepath.Join(parent, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))

	gitRun := func(args ...string) {
		t.Helper()
		c := exec.CommandContext(context.Background(), "git", args...)
		c.Dir = repo
		out, err := c.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	gitRun("init")
	gitRun("config", "user.email", "test@example.com")
	gitRun("config", "user.name", "Test User")
	gitRun("config", "core.autocrlf", "false")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".loop"), 0o755))

	n1Log := filepath.Join(parent, "n1_runs.log")
	cfg := config.DefaultConfig()
	cfg.Agents.Default = "fail-partial"
	var gateN1, gateN2 string
	if runtime.GOOS == "windows" {
		// On N1_DONE, agent is a no-op; on N2_PAUSE, fail-partial writes partial.txt and fails to trigger pause.
		cfg.Agents.Commands["fail-partial"] = []string{"cmd", "/C", "if exist pkg\\n1\\done.txt (mkdir pkg\\n2 2>nul & echo partial> pkg\\n2\\partial.txt & exit /B 1) else (exit /B 0)"}
		cfg.Agents.Commands["finish-resume"] = []string{"cmd", "/C", "if exist pkg\\n2\\partial.txt (echo done> pkg\\n2\\done.txt & exit /B 0) else (exit /B 2)"}
		gateN1 = "mkdir pkg\\n1 2>nul & echo ok> pkg\\n1\\done.txt & echo run>> " + n1Log
		gateN2 = "if exist pkg\\n2\\partial.txt (if exist pkg\\n2\\done.txt (exit /B 0) else (exit /B 1)) else (exit /B 1)"
	} else {
		cfg.Agents.Commands["fail-partial"] = []string{"sh", "-c", "if [ -f pkg/n1/done.txt ]; then mkdir -p pkg/n2 && echo partial > pkg/n2/partial.txt && exit 1; fi; exit 0"}
		cfg.Agents.Commands["finish-resume"] = []string{"sh", "-c", "test -f pkg/n2/partial.txt && echo done > pkg/n2/done.txt"}
		gateN1 = "mkdir -p pkg/n1 && echo ok > pkg/n1/done.txt && echo run >> '" + n1Log + "'"
		gateN2 = "test -f pkg/n2/partial.txt && test -f pkg/n2/done.txt"
	}
	rawCfg, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.ConfigPath(repo), rawCfg, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "README.md"), []byte("# bp resume\n"), 0o644))
	gitRun("add", "-A")
	gitRun("commit", "-m", "init")

	bp := &dag.Blueprint{
		Version:        "1",
		Name:           "resume-bp",
		MaxConcurrency: 1,
		MergePolicy:    dag.MergePolicyManual,
		Nodes: []dag.NodeSpec{
			{ID: "N1_DONE", WriteSet: []string{"pkg/n1/"}, GateCmd: gateN1, AllowEmptyTests: true},
			{ID: "N2_PAUSE", DependsOn: []string{"N1_DONE"}, WriteSet: []string{"pkg/n2/"}, GateCmd: gateN2, AllowEmptyTests: true},
		},
	}
	rawBP, err := yaml.Marshal(bp)
	require.NoError(t, err)
	bpFile := filepath.Join(repo, "BLUEPRINT.yaml")
	require.NoError(t, os.WriteFile(bpFile, rawBP, 0o644))

	stateDir := filepath.Join(parent, "resume-state")

	origTargetDir := targetDir
	origRunAgent := bpRunAgent
	origRunPolicy := bpRunMergePolicy
	origRunStateDir := bpRunStateDir
	origResumeAgent := bpResumeAgent
	origResumeStateDir := bpResumeStateDir
	origCleanupStateDir := bpCleanupStateDir
	origCleanupMerge := bpCleanupMerge
	origCleanupForce := bpCleanupForce
	t.Cleanup(func() {
		targetDir = origTargetDir
		bpRunAgent = origRunAgent
		bpRunMergePolicy = origRunPolicy
		bpRunStateDir = origRunStateDir
		bpResumeAgent = origResumeAgent
		bpResumeStateDir = origResumeStateDir
		bpCleanupStateDir = origCleanupStateDir
		bpCleanupMerge = origCleanupMerge
		bpCleanupForce = origCleanupForce
	})

	targetDir = repo
	bpRunAgent = "fail-partial"
	bpRunMergePolicy = dag.MergePolicyManual
	bpRunStateDir = stateDir
	var logs bytes.Buffer
	blueprintRunCmd.SetContext(context.Background())
	blueprintRunCmd.SetErr(&logs)
	t.Cleanup(func() { blueprintRunCmd.SetErr(nil) })

	// First run: N1_DONE passes and merges into loop/resume-bp; N2_PAUSE pauses on agent error.
	err = blueprintRunCmd.RunE(blueprintRunCmd, []string{bpFile})
	require.Error(t, err)
	require.ErrorIs(t, err, dag.ErrAgentPaused)

	stPaused, err := dag.LoadRunState(repo, stateDir, "resume-bp")
	require.NoError(t, err)
	require.Equal(t, dag.BlueprintStatusPaused, stPaused.Status)
	require.Equal(t, dag.NodeStatusPassed, stPaused.Nodes["N1_DONE"].Status, stPaused.Nodes["N1_DONE"].LastError)
	require.Equal(t, dag.NodeStatusPaused, stPaused.Nodes["N2_PAUSE"].Status, stPaused.Nodes["N2_PAUSE"].LastError)
	wtN2 := stPaused.Nodes["N2_PAUSE"].Worktree
	require.NotEmpty(t, wtN2)
	require.FileExists(t, filepath.Join(wtN2, "pkg", "n2", "partial.txt"))

	evPaused, err := state.Load(wtN2, "dag-N2_PAUSE")
	require.NoError(t, err)
	require.NotNil(t, evPaused.PendingResume)
	require.Equal(t, 1, evPaused.PendingResume.Round)

	// Main checkout must remain untouched before cleanup --merge.
	require.NoFileExists(t, filepath.Join(repo, "pkg", "n1", "done.txt"))
	require.NoFileExists(t, filepath.Join(repo, "pkg", "n2", "done.txt"))

	// Resume: skips N1_DONE, reuses N2_PAUSE worktree with pending_resume, finishes and passes.
	bpResumeAgent = "finish-resume"
	bpResumeStateDir = stateDir
	blueprintResumeCmd.SetContext(context.Background())
	blueprintResumeCmd.SetErr(&logs)
	t.Cleanup(func() { blueprintResumeCmd.SetErr(nil) })
	require.NoError(t, blueprintResumeCmd.RunE(blueprintResumeCmd, []string{"resume-bp"}))

	// N1_DONE gate must have executed exactly once (never re-run on resume).
	n1Raw, err := os.ReadFile(n1Log)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(n1Raw)), "\n")
	require.Len(t, lines, 1)

	stPassed, err := dag.LoadRunState(repo, stateDir, "resume-bp")
	require.NoError(t, err)
	require.Equal(t, dag.BlueprintStatusPassed, stPassed.Status)
	require.Equal(t, dag.NodeStatusPassed, stPassed.Nodes["N1_DONE"].Status)
	require.Equal(t, dag.NodeStatusPassed, stPassed.Nodes["N2_PAUSE"].Status)

	// Merge integration branch and verify both nodes' outputs land in the main checkout.
	bpCleanupStateDir = stateDir
	bpCleanupMerge = true
	bpCleanupForce = false
	require.NoError(t, blueprintCleanupCmd.RunE(blueprintCleanupCmd, []string{"resume-bp"}))
	require.FileExists(t, filepath.Join(repo, "pkg", "n1", "done.txt"))
	require.FileExists(t, filepath.Join(repo, "pkg", "n2", "partial.txt"))
	require.FileExists(t, filepath.Join(repo, "pkg", "n2", "done.txt"))
	require.Equal(t, 2, stPassed.Nodes["N2_PAUSE"].Attempts)

	// Resuming an already-merged blueprint must be rejected.
	err = blueprintResumeCmd.RunE(blueprintResumeCmd, []string{"resume-bp"})
	require.ErrorContains(t, err, "terminal status")
}

func TestRunCmd_PreservesFailFastFlag(t *testing.T) {
	require.NotNil(t, runCmd.Flags().Lookup("fail-fast"), "run command must keep --fail-fast flag")
}

func TestBlueprintCmd_ValidateChecksBaseBranchAndProtectNewFiles(t *testing.T) {
	parent := t.TempDir()
	t.Cleanup(func() { makeTempWritable(parent) })
	repo := filepath.Join(parent, "repo")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "pkg", "newmod"), 0o755))

	gitRun := func(args ...string) {
		t.Helper()
		c := exec.CommandContext(context.Background(), "git", args...)
		c.Dir = repo
		out, err := c.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	gitRun("init")
	gitRun("config", "user.email", "test@example.com")
	gitRun("config", "user.name", "Test User")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".loop"), 0o755))
	cfg := config.DefaultConfig()
	cfg.Gates.ProtectNewFiles = true
	rawCfg, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.ConfigPath(repo), rawCfg, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "pkg", "newmod", "mod.go"), []byte("package newmod\n"), 0o644))
	gitRun("add", "-A")
	gitRun("commit", "-m", "init")

	origTargetDir := targetDir
	t.Cleanup(func() { targetDir = origTargetDir })
	targetDir = repo

	// 1. Wrong base_branch must fail validate.
	wrongBase := filepath.Join(repo, "wrong-base.yaml")
	require.NoError(t, os.WriteFile(wrongBase, []byte("version: \"1\"\nname: \"wb\"\nbase_branch: \"does-not-exist\"\nnodes:\n  - id: \"N1\"\n    gate_cmd: \"echo ok\"\n"), 0o644))
	err = blueprintValidateCmd.RunE(blueprintValidateCmd, []string{wrongBase})
	require.ErrorContains(t, err, "base_branch")

	// 2. Stages-based node with protect_new_files=true and no existing test files must fail validate.
	deadlockBP := filepath.Join(repo, "deadlock.yaml")
	require.NoError(t, os.WriteFile(deadlockBP, []byte("version: \"1\"\nname: \"dl\"\nnodes:\n  - id: \"N1\"\n    write_set:\n      - \"pkg/newmod/\"\n    stages:\n      - name: \"unit\"\n        cmd: \"go test ./pkg/newmod/...\"\n"), 0o644))
	err = blueprintValidateCmd.RunE(blueprintValidateCmd, []string{deadlockBP})
	require.ErrorContains(t, err, "config conflict")
}

func TestBlueprintCmd_GraphFormatsAndValidation(t *testing.T) {
	repo := t.TempDir()
	stateDir := filepath.Join(t.TempDir(), "bp-states")
	bpFile := filepath.Join(repo, "BLUEPRINT.yaml")
	require.NoError(t, os.WriteFile(bpFile, []byte(`version: "1"
name: "graph-cli"
max_concurrency: 2
merge_policy: "manual"
nodes:
  - id: "N1_CORE"
    write_set: ["pkg/core/"]
    gate_cmd: "echo core"
  - id: "N2_API"
    depends_on: ["N1_CORE"]
    write_set: ["pkg/api/"]
    gate_cmd: "echo api"
`), 0o644))
	require.NoError(t, dag.SaveRunState(repo, stateDir, &dag.BlueprintRunState{
		Name:          "graph-cli",
		BlueprintPath: bpFile,
		Status:        dag.BlueprintStatusPassed,
		MergePolicy:   dag.MergePolicyManual,
		Nodes: map[string]*dag.NodeRunState{
			"N1_CORE": {ID: "N1_CORE", TaskName: "dag-N1_CORE", Status: dag.NodeStatusPassed, Attempts: 1},
			"N2_API":  {ID: "N2_API", TaskName: "dag-N2_API", Status: dag.NodeStatusPassed, Attempts: 2},
		},
	}))

	origTargetDir := targetDir
	origFormat := bpGraphFormat
	origJSON := bpGraphJSON
	origStateDir := bpGraphStateDir
	origMaxConc := bpGraphMaxConcurrency
	origWatch := bpGraphWatch
	t.Cleanup(func() {
		targetDir = origTargetDir
		bpGraphFormat = origFormat
		bpGraphJSON = origJSON
		bpGraphStateDir = origStateDir
		bpGraphMaxConcurrency = origMaxConc
		bpGraphWatch = origWatch
		blueprintGraphCmd.SetOut(nil)
	})
	targetDir = repo
	bpGraphStateDir = stateDir
	bpGraphMaxConcurrency = 0
	bpGraphWatch = 0

	// 1. Default ASCII graph by run name.
	var out bytes.Buffer
	bpGraphFormat = dag.GraphFormatASCII
	bpGraphJSON = false
	blueprintGraphCmd.SetContext(context.Background())
	blueprintGraphCmd.SetOut(&out)
	require.NoError(t, blueprintGraphCmd.RunE(blueprintGraphCmd, []string{"graph-cli"}))
	require.Contains(t, out.String(), "Blueprint: graph-cli")
	require.Contains(t, out.String(), "[PASS] N1_CORE")
	require.Contains(t, out.String(), "[PASS] N2_API")

	// 2. Mermaid graph by YAML path (overlays matching run.json).
	out.Reset()
	bpGraphFormat = dag.GraphFormatMermaid
	require.NoError(t, blueprintGraphCmd.RunE(blueprintGraphCmd, []string{bpFile}))
	require.Contains(t, out.String(), "flowchart LR")
	require.Contains(t, out.String(), "N1 --> N2")
	require.Contains(t, out.String(), ":::passed")

	// 3. JSON shorthand.
	out.Reset()
	bpGraphFormat = dag.GraphFormatASCII
	bpGraphJSON = true
	require.NoError(t, blueprintGraphCmd.RunE(blueprintGraphCmd, []string{"graph-cli"}))
	var view dag.GraphView
	require.NoError(t, json.Unmarshal(out.Bytes(), &view))
	require.Equal(t, 2, view.PassedNodes)
	require.Len(t, view.Edges, 1)

	// 4. Reject --watch with non-ASCII format and negative duration.
	bpGraphJSON = false
	bpGraphFormat = dag.GraphFormatMermaid
	bpGraphWatch = time.Second
	err := blueprintGraphCmd.RunE(blueprintGraphCmd, []string{"graph-cli"})
	require.ErrorContains(t, err, "--watch")

	bpGraphFormat = dag.GraphFormatASCII
	bpGraphWatch = -time.Second
	err = blueprintGraphCmd.RunE(blueprintGraphCmd, []string{"graph-cli"})
	require.ErrorContains(t, err, "non-negative")

	// 5. Same-name non-YAML file in rootDir must not shadow an existing run.json.
	require.NoError(t, os.WriteFile(filepath.Join(repo, "graph-cli"), []byte("not yaml"), 0o644))
	out.Reset()
	bpGraphWatch = 0
	require.NoError(t, blueprintGraphCmd.RunE(blueprintGraphCmd, []string{"graph-cli"}))
	require.Contains(t, out.String(), "Blueprint: graph-cli")

	// 6. --watch stops automatically once run.json reaches a terminal state without clearing initial non-TTY frame.
	require.NoError(t, dag.SaveRunState(repo, stateDir, &dag.BlueprintRunState{
		Name:          "graph-cli",
		BlueprintPath: bpFile,
		Status:        dag.BlueprintStatusRunning,
		MergePolicy:   dag.MergePolicyManual,
		Nodes: map[string]*dag.NodeRunState{
			"N1_CORE": {ID: "N1_CORE", Status: dag.NodeStatusRunning},
			"N2_API":  {ID: "N2_API", Status: dag.NodeStatusPending},
		},
	}))
	go func() {
		time.Sleep(40 * time.Millisecond)
		_ = dag.SaveRunState(repo, stateDir, &dag.BlueprintRunState{
			Name:          "graph-cli",
			BlueprintPath: bpFile,
			Status:        dag.BlueprintStatusPassed,
			MergePolicy:   dag.MergePolicyManual,
			Nodes: map[string]*dag.NodeRunState{
				"N1_CORE": {ID: "N1_CORE", Status: dag.NodeStatusPassed},
				"N2_API":  {ID: "N2_API", Status: dag.NodeStatusPassed},
			},
		})
	}()
	out.Reset()
	bpGraphWatch = 25 * time.Millisecond
	require.NoError(t, blueprintGraphCmd.RunE(blueprintGraphCmd, []string{"graph-cli"}))
	require.NotContains(t, out.String(), "\x1b[H\x1b[2J")
	require.Contains(t, out.String(), "status=running")
	require.Contains(t, out.String(), "status=passed")
}
