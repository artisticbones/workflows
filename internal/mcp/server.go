package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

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
		rep := gate.RunDoctor(ctx, rootDir)
		b, _ := json.MarshalIndent(rep, "", "  ")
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
		res, err := gate.VerifyTask(ctx, rootDir, taskName)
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
		mcplib.WithPromptDescription("Session instructions injecting zero-interruption rules and user AGENTS.md."),
		mcplib.WithArgument("agents_file", mcplib.ArgumentDescription("Optional path to user-provided AGENTS.md or agent.md")),
	)
	s.AddPrompt(wfPrompt, func(ctx context.Context, req mcplib.GetPromptRequest) (*mcplib.GetPromptResult, error) {
		promptText := buildWorkflowPrompt(rootDir, req.Params.Arguments["agents_file"])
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

func buildWorkflowPrompt(rootDir, agentsFile string) string {
	var sb strings.Builder
	sb.WriteString(workflowSessionPrompt)

	var candidate string
	if strings.TrimSpace(agentsFile) != "" {
		candidate = agentsFile
	} else if files := config.ResolveAgentsFiles(rootDir); len(files) > 0 {
		candidate = files[0]
	}
	if candidate != "" {
		if raw, err := os.ReadFile(candidate); err == nil && len(raw) > 0 {
			sb.WriteString("\n\n## Project Guidelines\n")
			sb.Write(raw)
		}
	}
	return sb.String()
}

const workflowSessionPrompt = `## 会话执行指令
1. 不要向用户提问，遇到歧义直接按现有代码上下文自主决策。
2. 每个任务的实施都要沿用代码本身风格。
3. 改动范围采用最小改动原则，非必要不增加无谓的抽象实体。
4. 只关心本身分配到的任务，不触碰无关模块。
5. 每次代码修改后调用 loop_verify(task_name) 执行脚本门禁验证；收到 RETRY 则按报错继续修复，仅在 PASS 或 STOP_* 时结束。`
