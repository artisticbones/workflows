// Package mcp exposes looper's deterministic tools and session prompt over stdio MCP.
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/gate"
	"github.com/artisticbones/workflows/pkg/sandbox"
)

// ServerInfo describes registered tools and prompts for inspection and testing.
type ServerInfo struct {
	Server  *server.MCPServer
	Tools   []string
	Prompts []string
}

// NewServer builds the looper MCPServer with all core tools and session workflow prompt.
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
		return jsonToolResult(gate.RunDoctor(ctx, rootDir)), nil
	})
	info.Tools = append(info.Tools, "loop_doctor")

	// 2. loop_verify
	verifyTool := mcplib.NewTool(
		"loop_verify",
		mcplib.WithDescription("Run anti-cheat protected-file check, multi-stage gates (unit/mock/smoke/e2e), patch-loop rollback, and return VerifyResult JSON."),
		mcplib.WithString("task_name", mcplib.Required(), mcplib.Description("Task identifier for state tracking")),
		mcplib.WithString("stage", mcplib.Description("Optional specific stage name (defaults to current active pipeline stage)")),
	)
	s.AddTool(verifyTool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		taskName := strings.TrimSpace(req.GetString("task_name", ""))
		if taskName == "" {
			taskName = "default"
		}
		stageName := strings.TrimSpace(req.GetString("stage", ""))
		res, err := gate.VerifyTask(ctx, rootDir, taskName, stageName)
		if err != nil {
			return mcplib.NewToolResultError(fmt.Sprintf("verify failed: %v", err)), nil
		}
		return jsonToolResult(res), nil
	})
	info.Tools = append(info.Tools, "loop_verify")

	// 3. loop_report
	reportTool := mcplib.NewTool(
		"loop_report",
		mcplib.WithDescription("Generate deterministic completion and human-decision REPORT.md (facts only, no suggested solutions)."),
		mcplib.WithString("task_name", mcplib.Required(), mcplib.Description("Task identifier")),
	)
	s.AddTool(reportTool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		taskName := strings.TrimSpace(req.GetString("task_name", ""))
		if taskName == "" {
			taskName = "default"
		}
		rep, err := gate.GenerateTaskReport(ctx, rootDir, taskName)
		if err != nil {
			return mcplib.NewToolResultError(fmt.Sprintf("generate report failed: %v", err)), nil
		}
		return jsonToolResult(rep), nil
	})
	info.Tools = append(info.Tools, "loop_report")

	// 3. loop_start
	startTool := mcplib.NewTool(
		"loop_start",
		mcplib.WithDescription("Create an isolated git worktree in the configured directory on branch loop/<task>."),
		mcplib.WithString("task_name", mcplib.Required(), mcplib.Description("Task identifier")),
	)
	s.AddTool(startTool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		taskName := strings.TrimSpace(req.GetString("task_name", ""))
		if taskName == "" {
			return mcplib.NewToolResultError("task_name is required"), nil
		}
		wtPath, err := gate.StartTask(ctx, rootDir, taskName)
		if err != nil {
			return mcplib.NewToolResultError(fmt.Sprintf("start sandbox: %v", err)), nil
		}
		return jsonToolResult(map[string]string{
			"worktree_path": wtPath,
			"branch":        sandbox.BranchName(taskName),
		}), nil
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
		taskName := strings.TrimSpace(req.GetString("task_name", ""))
		if taskName == "" {
			return mcplib.NewToolResultError("task_name is required"), nil
		}
		merge := req.GetBool("merge", false)
		force := req.GetBool("force", false)
		if err := gate.CleanupTask(ctx, rootDir, taskName, merge, force); err != nil {
			return mcplib.NewToolResultError(fmt.Sprintf("cleanup failed: %v", err)), nil
		}
		return jsonToolResult(map[string]string{"cleaned": taskName}), nil
	})
	info.Tools = append(info.Tools, "loop_cleanup")

	// Prompt: loop_workflow
	wfPrompt := mcplib.NewPrompt(
		"loop_workflow",
		mcplib.WithPromptDescription("Session instructions injecting zero-interruption rules and user AGENTS.md."),
		mcplib.WithArgument("agents_file", mcplib.ArgumentDescription("Optional path to user-provided AGENTS.md or agent.md")),
	)
	s.AddPrompt(wfPrompt, func(ctx context.Context, req mcplib.GetPromptRequest) (*mcplib.GetPromptResult, error) {
		promptText, err := buildWorkflowPrompt(rootDir, req.Params.Arguments["agents_file"])
		if err != nil {
			return nil, err
		}
		return mcplib.NewGetPromptResult(
			"looper session workflow",
			[]mcplib.PromptMessage{
				mcplib.NewPromptMessage(
					mcplib.RoleUser,
					mcplib.NewTextContent(promptText),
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

func jsonToolResult(v any) *mcplib.CallToolResult {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return mcplib.NewToolResultError(fmt.Sprintf("marshal result: %v", err))
	}
	return mcplib.NewToolResultText(string(b))
}

func buildWorkflowPrompt(rootDir, agentsFile string) (string, error) {
	instructions, err := config.BuildSessionInstructions(rootDir, agentsFile)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	sb.WriteString(instructions)
	cfg, cfgErr := config.LoadOptional(rootDir)
	if cfgErr != nil {
		return "", fmt.Errorf("load config for workflow prompt: %w", cfgErr)
	}
	if cfg != nil {
		sb.WriteString(cfg.Gates.FormatRequiredDocsSection())
	}
	sb.WriteString("\n\n- 每次代码修改后调用 loop_verify(task_name) 推进当前阶段门禁；收到 RETRY 则按报错继续修复，收到 STAGE_PASSED 或 STAGE_ROLLED_BACK 则继续下一阶段，仅在 PASS 或 STOP_* 时结束并可调用 loop_report(task_name) 查看交付报告。")
	return sb.String(), nil
}
