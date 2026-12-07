package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"

	"github.com/artisticbones/workflows/internal/config"
	"github.com/artisticbones/workflows/internal/gate"
	"github.com/artisticbones/workflows/internal/sandbox"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// ServerInfo describes registered tools and prompts for inspection/testing.
type ServerInfo struct {
	Server  *server.MCPServer
	Tools   []string
	Prompts []string
}

// NewServer builds the looper MCPServer with all core tools and workflow prompt.
func NewServer(rootDir string) *ServerInfo {
	s := server.NewMCPServer(
		"looper",
		"0.1.0",
		server.WithToolCapabilities(true),
		server.WithPromptCapabilities(true),
	)

	info := &ServerInfo{Server: s}

	// 1. loop_doctor
	doctorTool := mcplib.NewTool(
		"loop_doctor",
		mcplib.WithDescription("Check git, repository status, and .loop/config.yaml health."),
	)
	s.AddTool(doctorTool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		report := map[string]any{
			"root_dir": rootDir,
		}
		if out, err := exec.CommandContext(ctx, "git", "--version").CombinedOutput(); err != nil {
			report["git_ok"] = false
			report["git_error"] = err.Error()
		} else {
			report["git_ok"] = true
			report["git_version"] = string(out)
		}
		cfg, err := config.Load(rootDir)
		if err != nil {
			report["config_ok"] = false
			report["config_error"] = err.Error()
		} else {
			report["config_ok"] = true
			report["test_cmd"] = cfg.Gates.TestCmd
			report["max_rounds"] = cfg.CircuitBreaker.MaxRounds
		}
		b, _ := json.MarshalIndent(report, "", "  ")
		return mcplib.NewToolResultText(string(b)), nil
	})
	info.Tools = append(info.Tools, "loop_doctor")

	// 2. loop_verify
	verifyTool := mcplib.NewTool(
		"loop_verify",
		mcplib.WithDescription("Run anti-cheat protected-file check, lint/test gates, error-hash circuit breaker, and return VerifyResult JSON."),
		mcplib.WithString("task_name", mcplib.Required(), mcplib.Description("Task identifier for state tracking")),
	)
	s.AddTool(verifyTool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		taskName := req.GetString("task_name", "default")
		cfg, err := config.Load(rootDir)
		if err != nil {
			return mcplib.NewToolResultError(fmt.Sprintf("load config: %v", err)), nil
		}
		sb := sandbox.NewGitManager(rootDir)
		runner := gate.NewGateRunner(rootDir, cfg, sb)
		res, err := runner.Verify(ctx, taskName)
		if err != nil {
			return mcplib.NewToolResultError(fmt.Sprintf("verify failed: %v", err)), nil
		}
		b, _ := json.MarshalIndent(res, "", "  ")
		return mcplib.NewToolResultText(string(b)), nil
	})
	info.Tools = append(info.Tools, "loop_verify")

	// 3. loop_start
	startTool := mcplib.NewTool(
		"loop_start",
		mcplib.WithDescription("Create an isolated git worktree ../wt-<task> on branch loop/<task>."),
		mcplib.WithString("task_name", mcplib.Required(), mcplib.Description("Task identifier")),
	)
	s.AddTool(startTool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		taskName := req.GetString("task_name", "")
		if taskName == "" {
			return mcplib.NewToolResultError("task_name is required"), nil
		}
		sb := sandbox.NewGitManager(rootDir)
		wtPath, err := sb.Create(ctx, taskName)
		if err != nil {
			return mcplib.NewToolResultError(fmt.Sprintf("start sandbox: %v", err)), nil
		}
		return mcplib.NewToolResultText(fmt.Sprintf(`{"worktree_path": %q, "branch": %q}`, wtPath, sandbox.BranchName(taskName))), nil
	})
	info.Tools = append(info.Tools, "loop_start")

	// 4. loop_cleanup
	cleanupTool := mcplib.NewTool(
		"loop_cleanup",
		mcplib.WithDescription("Merge optional loop/<task> branch and remove worktree."),
		mcplib.WithString("task_name", mcplib.Required(), mcplib.Description("Task identifier")),
		mcplib.WithBoolean("merge", mcplib.Description("Merge loop/<task> into current branch before cleanup")),
		mcplib.WithBoolean("force", mcplib.Description("Force removal of unmerged worktree and branch")),
	)
	s.AddTool(cleanupTool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		taskName := req.GetString("task_name", "")
		if taskName == "" {
			return mcplib.NewToolResultError("task_name is required"), nil
		}
		merge := req.GetBool("merge", false)
		force := req.GetBool("force", false)
		sb := sandbox.NewGitManager(rootDir)
		if err := sb.Cleanup(ctx, taskName, merge, force); err != nil {
			return mcplib.NewToolResultError(fmt.Sprintf("cleanup failed: %v", err)), nil
		}
		return mcplib.NewToolResultText(fmt.Sprintf(`{"cleaned": %q}`, taskName)), nil
	})
	info.Tools = append(info.Tools, "loop_cleanup")

	// Prompt: loop_workflow
	wfPrompt := mcplib.NewPrompt(
		"loop_workflow",
		mcplib.WithPromptDescription("Zero-interruption closed-loop engineering instructions for coding agents."),
	)
	s.AddPrompt(wfPrompt, func(ctx context.Context, req mcplib.GetPromptRequest) (*mcplib.GetPromptResult, error) {
		return mcplib.NewGetPromptResult(
			"looper closed-loop workflow",
			[]mcplib.PromptMessage{
				mcplib.NewPromptMessage(
					mcplib.RoleUser,
					mcplib.NewTextContent(workflowPromptText),
				),
			},
		), nil
	})
	info.Prompts = append(info.Prompts, "loop_workflow")

	return info
}

// ServeStdio starts the MCP server over stdin/stdout.
func ServeStdio(rootDir string) error {
	info := NewServer(rootDir)
	return server.ServeStdio(info.Server)
}

const workflowPromptText = `You are operating under looper's deterministic closed-loop workflow:
1. Do not ask confirmation questions; follow repository conventions and .loop/SPEC.md.
2. Never modify protected test files (*_test.go) or .loop/SPEC.md during implementation/fix rounds.
3. After every implementation edit, you MUST call the MCP tool loop_verify(task_name).
4. If decision == "RETRY", fix the errors reported in error_tail and call loop_verify again.
5. Only stop and report when decision == "PASS" or decision starts with "STOP_".`
