//go:build smoke

package cmd_test

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/artisticbones/workflows/pkg/config"
)

func TestSmoke_AllCLISubcommands(t *testing.T) {
	bin := buildLooperBinary(t)
	repo, gitRun := initTempGitRepo(t)

	// 1. --help
	out, stderr, err := runLooper(t, bin, "--help")
	require.NoError(t, err, out+stderr)
	require.Contains(t, out, "looper")

	// 2. init
	out, stderr, err = runLooper(t, bin, "init", "--dir", repo, "--lang", "go")
	require.NoError(t, err, out+stderr)
	require.FileExists(t, filepath.Join(repo, ".loop", "config.yaml"))
	require.FileExists(t, filepath.Join(repo, ".loop", "SPEC.md"))
	require.FileExists(t, filepath.Join(repo, ".loop", "AGENTS.md"))

	// Configure fast deterministic single-stage test command for smoke verification.
	cfg, err := config.Load(repo)
	require.NoError(t, err)
	cfg.Gates.LintCmd = ""
	cfg.Gates.Stages = nil
	if runtime.GOOS == "windows" {
		cfg.Gates.TestCmd = "cmd /C exit /b 0"
	} else {
		cfg.Gates.TestCmd = "true"
	}
	raw, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.ConfigPath(repo), raw, 0o644))

	gitRun("add", "-A")
	gitRun("commit", "-m", "initial commit")

	// 3. doctor --json
	out, stderr, err = runLooper(t, bin, "doctor", "--dir", repo, "--json")
	require.NoError(t, err, out+stderr)
	var doc map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &doc))
	require.Equal(t, true, doc["git_ok"])
	require.Equal(t, true, doc["config_ok"])

	// 4. audit --prompt-only --json
	out, stderr, err = runLooper(t, bin, "audit", "--dir", repo, "--prompt-only", "--json")
	require.NoError(t, err, out+stderr)
	var auditRep map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &auditRep))
	require.NotEmpty(t, auditRep["prompt"])

	// 5. start
	out, stderr, err = runLooper(t, bin, "start", "smoke-task", "--dir", repo)
	require.NoError(t, err, out+stderr)
	require.Contains(t, out, "wt-smoke-task")

	// 6. verify --json
	out, stderr, err = runLooper(t, bin, "verify", "--dir", repo, "--task", "smoke-task", "--json")
	require.NoError(t, err, out+stderr)
	var verifyRep map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &verifyRep))
	require.Equal(t, "PASS", verifyRep["decision"])

	// 7. report --json
	out, stderr, err = runLooper(t, bin, "report", "--dir", repo, "--task", "smoke-task", "--json")
	require.NoError(t, err, out+stderr)
	var rep map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &rep))
	require.Equal(t, float64(100), rep["completion_rate"])

	// 8. cleanup --force
	out, stderr, err = runLooper(t, bin, "cleanup", "smoke-task", "--dir", repo, "--force")
	require.NoError(t, err, out+stderr)

	// 9. mcp stdio handshake
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	mcpCmd := exec.CommandContext(ctx, bin, "mcp", "--dir", repo)
	stdin, err := mcpCmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := mcpCmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, mcpCmd.Start())

	initReq := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"smoke","version":"1.0"}}}` + "\n"
	_, err = stdin.Write([]byte(initReq))
	require.NoError(t, err)

	reader := bufio.NewReader(stdout)
	line, err := reader.ReadString('\n')
	require.NoError(t, err)
	require.Contains(t, line, `"looper"`)

	listReq := `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}` + "\n"
	_, err = stdin.Write([]byte(listReq))
	require.NoError(t, err)

	toolsLine, err := reader.ReadString('\n')
	require.NoError(t, err)
	require.Contains(t, toolsLine, "loop_doctor")
	require.Contains(t, toolsLine, "loop_verify")
	require.Contains(t, toolsLine, "loop_report")
	require.Contains(t, toolsLine, "loop_start")
	require.Contains(t, toolsLine, "loop_cleanup")

	_ = stdin.Close()
	_ = mcpCmd.Wait()
}
