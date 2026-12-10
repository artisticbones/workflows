//go:build e2e

package cmd_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/artisticbones/workflows/pkg/config"
)

func TestE2E_FullMultiStageLifecycleAndAntiCheat(t *testing.T) {
	bin := buildLooperBinary(t)
	repo, gitRun := initTempGitRepo(t)

	// 1. Seed a historical file and a protected test file in the target repo.
	require.NoError(t, os.WriteFile(filepath.Join(repo, "app.go"), []byte("package app\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "app_test.go"), []byte("package app\n// original test\n"), 0o644))

	// 2. Initialize looper config and configure a 3-stage pipeline (unit PASS, mock patch-loop rollback, e2e PASS)
	// plus a mock read-only audit agent.
	out, stderr, err := runLooper(t, bin, "init", "--dir", repo, "--lang", "go")
	require.NoError(t, err, out+stderr)

	verdictFile := filepath.Join(t.TempDir(), "audit_verdict.json")
	require.NoError(t, os.WriteFile(verdictFile, []byte(`{"has_high_risk":false,"findings":[]}`), 0o644))

	cfg, err := config.Load(repo)
	require.NoError(t, err)
	cfg.Gates.LintCmd = ""
	cfg.CircuitBreaker.MaxRounds = 3
	if runtime.GOOS == "windows" {
		cfg.Agents.AuditCommands["mock"] = []string{"cmd", "/C", "type " + verdictFile}
		cfg.Gates.Stages = []config.StageConfig{
			{Name: "unit", Cmd: "exit /b 0", ContinueOnFail: false},
			{Name: "mock", Cmd: "echo --- FAIL: TestMockGateway & exit /b 1", ContinueOnFail: true},
			{Name: "e2e", Cmd: "exit /b 0", ContinueOnFail: false},
		}
	} else {
		cfg.Agents.AuditCommands["mock"] = []string{"sh", "-c", "cat " + verdictFile}
		cfg.Gates.Stages = []config.StageConfig{
			{Name: "unit", Cmd: "true", ContinueOnFail: false},
			{Name: "mock", Cmd: "echo '--- FAIL: TestMockGateway' && false", ContinueOnFail: true},
			{Name: "e2e", Cmd: "true", ContinueOnFail: false},
		}
	}
	raw, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.ConfigPath(repo), raw, 0o644))

	gitRun("add", "-A")
	gitRun("commit", "-m", "initial project commit")

	// 3. Audit passes with mock read-only CLI.
	out, stderr, err = runLooper(t, bin, "audit", "--dir", repo, "--agent", "mock", "--json")
	require.NoError(t, err, out+stderr)
	var auditRep map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &auditRep))
	require.Equal(t, false, auditRep["has_high_risk"])

	// 4. Start isolated worktree.
	out, stderr, err = runLooper(t, bin, "start", "e2e-flow", "--dir", repo)
	require.NoError(t, err, out+stderr)
	wtPath := filepath.Join(filepath.Dir(repo), "wt-e2e-flow")
	require.DirExists(t, wtPath)

	// 5. Anti-cheat: tamper with protected app_test.go and .loop/SPEC.md inside worktree, plus a legitimate edit to app.go.
	require.NoError(t, os.WriteFile(filepath.Join(wtPath, "app_test.go"), []byte("package app\n// tampered\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(wtPath, ".loop", "SPEC.md"), []byte("# tampered spec\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(wtPath, "app.go"), []byte("package app\n// feature impl\n"), 0o644))

	// Stage 1 (unit): reverts protected files and advances to mock.
	out, stderr, err = runLooper(t, bin, "verify", "--dir", repo, "--task", "e2e-flow", "--json")
	require.NoError(t, err, out+stderr)
	var r1 map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &r1))
	require.Equal(t, "STAGE_PASSED", r1["decision"])
	require.Equal(t, "mock", r1["next_stage"])
	violated, ok := r1["violated_files"].([]any)
	require.True(t, ok)
	require.Len(t, violated, 2)

	// Confirm app_test.go was reverted while legitimate app.go change survived.
	testContent, err := os.ReadFile(filepath.Join(wtPath, "app_test.go"))
	require.NoError(t, err)
	require.Contains(t, string(testContent), "original test")
	appContent, err := os.ReadFile(filepath.Join(wtPath, "app.go"))
	require.NoError(t, err)
	require.Contains(t, string(appContent), "feature impl")

	// Stage 2 (mock): round 1 RETRY (non-zero exit), round 2 identical error triggers PATCH_LOOP_OSCILLATION -> STAGE_ROLLED_BACK -> advances to e2e.
	require.NoError(t, os.WriteFile(filepath.Join(wtPath, "app.go"), []byte("package app\n// mock attempt\n"), 0o644))
	out, stderr, err = runLooper(t, bin, "verify", "--dir", repo, "--task", "e2e-flow", "--json")
	require.Error(t, err, "RETRY must return non-zero exit code")
	var r2a map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &r2a), out+stderr)
	require.Equal(t, "RETRY", r2a["decision"])

	out, stderr, err = runLooper(t, bin, "verify", "--dir", repo, "--task", "e2e-flow", "--json")
	require.NoError(t, err, out+stderr)
	var r2b map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &r2b))
	require.Equal(t, "STAGE_ROLLED_BACK", r2b["decision"])
	require.Equal(t, true, r2b["rolled_back"])
	require.Equal(t, "e2e", r2b["next_stage"])

	// Confirm mock attempt was rolled back to unit checkpoint.
	appAfterRB, err := os.ReadFile(filepath.Join(wtPath, "app.go"))
	require.NoError(t, err)
	require.NotContains(t, string(appAfterRB), "mock attempt")
	require.Contains(t, string(appAfterRB), "feature impl")

	// Stage 3 (e2e): passes and generates final REPORT.md.
	out, stderr, err = runLooper(t, bin, "verify", "--dir", repo, "--task", "e2e-flow", "--json")
	require.NoError(t, err, out+stderr)
	var r3 map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &r3))
	require.Equal(t, "PASS", r3["decision"])
	reportFile, ok := r3["report_file"].(string)
	require.True(t, ok)
	require.FileExists(t, reportFile)

	// 6. Verify fact-only REPORT.md content (completion rate + historical file attribution + no suggestions).
	reportBytes, err := os.ReadFile(reportFile)
	require.NoError(t, err)
	reportText := string(reportBytes)
	require.Contains(t, reportText, "66%")
	require.Contains(t, reportText, "TestMockGateway")
	require.Contains(t, reportText, "app.go")
	require.Contains(t, reportText, "是（涉及任务前已存在的历史文件）")
	require.NotContains(t, reportText, "warning:")
	require.Contains(t, reportText, "不输出任何建议方案")
	require.NotContains(t, reportText, "**建议方案**")

	// 7. Cleanup with --merge integrates loop/e2e-flow into main branch and removes worktree.
	out, stderr, err = runLooper(t, bin, "cleanup", "e2e-flow", "--dir", repo, "--merge")
	require.NoError(t, err, out+stderr)
	require.NoDirExists(t, wtPath)

	mergedApp, err := os.ReadFile(filepath.Join(repo, "app.go"))
	require.NoError(t, err)
	require.Contains(t, string(mergedApp), "feature impl")
}

func TestE2E_OuterLoopRunCommand(t *testing.T) {
	bin := buildLooperBinary(t)
	repo, gitRun := initTempGitRepo(t)

	out, stderr, err := runLooper(t, bin, "init", "--dir", repo, "--lang", "go")
	require.NoError(t, err, out+stderr)

	cfg, err := config.Load(repo)
	require.NoError(t, err)
	cfg.Gates.LintCmd = ""
	cfg.Gates.Stages = nil
	cfg.CircuitBreaker.MaxRounds = 3
	if runtime.GOOS == "windows" {
		cfg.Gates.TestCmd = "if exist delivered.txt (exit /b 0) else (echo FAILED: missing delivered.txt & exit /b 1)"
		cfg.Agents.Commands["mock"] = []string{"cmd", "/C", "echo done > delivered.txt"}
	} else {
		cfg.Gates.TestCmd = "if [ -f delivered.txt ]; then exit 0; else echo 'FAILED: missing delivered.txt'; exit 1; fi"
		cfg.Agents.Commands["mock"] = []string{"sh", "-c", "echo done > delivered.txt"}
	}
	raw, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.ConfigPath(repo), raw, 0o644))

	gitRun("add", "-A")
	gitRun("commit", "-m", "initial commit")

	out, stderr, err = runLooper(t, bin, "run", "e2e-outer", "--dir", repo, "--agent", "mock")
	require.NoError(t, err, out+stderr)
	require.Contains(t, out, "PASS!")

	out, stderr, err = runLooper(t, bin, "cleanup", "e2e-outer", "--dir", repo, "--merge")
	require.NoError(t, err, out+stderr)
	require.FileExists(t, filepath.Join(repo, "delivered.txt"))
}
