package cmd

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/artisticbones/workflows/pkg/config"
)

func TestRunCmd_BlueprintFlagRegisteredAndExecutesDAG(t *testing.T) {
	flag := runCmd.Flags().Lookup("blueprint")
	require.NotNil(t, flag, "run command must expose --blueprint flag")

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
	require.NoError(t, os.WriteFile(filepath.Join(repo, "README.md"), []byte("# cmd dag\n"), 0o644))
	gitRun("add", "-A")
	gitRun("commit", "-m", "init")

	var gateCmd string
	if runtime.GOOS == "windows" {
		gateCmd = "mkdir pkg\\ok && echo pass > pkg\\ok\\done.txt"
	} else {
		gateCmd = "mkdir -p pkg/ok && echo pass > pkg/ok/done.txt"
	}
	bpContent := "version: \"1\"\nname: \"cmd-smoke\"\nmax_concurrency: 2\nnodes:\n  - id: \"N1_OK\"\n    write_set:\n      - \"pkg/ok/\"\n    gate_cmd: '" + gateCmd + "'\n"
	bpFile := filepath.Join(repo, "BLUEPRINT.yaml")
	require.NoError(t, os.WriteFile(bpFile, []byte(bpContent), 0o644))

	origTargetDir := targetDir
	origBlueprint := runBlueprint
	origAgent := runAgent
	t.Cleanup(func() {
		targetDir = origTargetDir
		runBlueprint = origBlueprint
		runAgent = origAgent
	})

	targetDir = repo
	runBlueprint = bpFile
	runAgent = "test-agent"

	runCmd.SetContext(context.Background())
	var logs bytes.Buffer
	runCmd.SetErr(&logs)
	t.Cleanup(func() { runCmd.SetErr(nil) })
	err = runCmd.RunE(runCmd, nil)
	require.NoError(t, err)
	for _, want := range []string{"ts=", "blueprint started", "node=N1_OK", "agent started", "agent completed", "gate decision", "decision=PASS", "changed_files=1", "evidence archived", "worktree cleaned", "command completed"} {
		require.Contains(t, logs.String(), want)
	}
	require.NotContains(t, logs.String(), gateCmd)
	require.FileExists(t, filepath.Join(repo, "pkg", "ok", "done.txt"))

	// Backward compatibility: without --blueprint and without <task>, runCmd must reject missing arg.
	runBlueprint = ""
	err = runCmd.RunE(runCmd, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "accepts 1 arg(s)")
}
