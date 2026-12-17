// Package mcp exposes looper's deterministic tools and session prompt over stdio MCP.
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	stdlog "log"
	"os"
	"path/filepath"
	"strings"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/gate"
	"github.com/artisticbones/workflows/pkg/loop"
	"github.com/artisticbones/workflows/pkg/sandbox"
	"github.com/artisticbones/workflows/pkg/state"
)

// verifyToolResponse wraps gate.VerifyResult with circuit-breaker status and phase handoff hints.
type verifyToolResponse struct {
	*gate.VerifyResult
	CurrentPhase    string              `json:"current_phase,omitempty"`
	PhaseTransition string              `json:"phase_transition,omitempty"`
	CircuitStatus   string              `json:"circuit_status"`
	BreakerState    *state.BreakerState `json:"breaker_state,omitempty"`
}

// ServerInfo describes registered tools and prompts for inspection and testing.
type ServerInfo struct {
	Server  *server.MCPServer
	Tools   []string
	Prompts []string
}

// NewServer builds the looper MCPServer with all core tools and session workflow prompt.
// An empty rootDir enables per-request project selection.
func NewServer(rootDir string) *ServerInfo {
	s := server.NewMCPServer(
		"looper",
		"0.1.0",
		server.WithToolCapabilities(true),
		server.WithPromptCapabilities(true),
	)

	info := &ServerInfo{Server: s}
	resolve := projectResolver{fixed: rootDir, roots: s.RequestRoots}
	addTool := func(tool mcplib.Tool, handler func(context.Context, mcplib.CallToolRequest, string) (*mcplib.CallToolResult, error)) {
		if rootDir == "" {
			mcplib.WithString("project_dir", mcplib.Description(projectDescription))(&tool)
		}
		s.AddTool(tool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			raw, provided := req.GetArguments()["project_dir"]
			path, ok := raw.(string)
			if provided && (!ok || strings.TrimSpace(path) == "") {
				return mcplib.NewToolResultError(projectDescription), nil
			}
			dir, err := resolve.directory(ctx, path)
			if err != nil {
				return mcplib.NewToolResultError(err.Error()), nil
			}
			return handler(ctx, req, dir)
		})
		info.Tools = append(info.Tools, tool.Name)
	}

	// 1. loop_doctor
	doctorTool := mcplib.NewTool(
		"loop_doctor",
		mcplib.WithDescription("Check git, repository status, and .loop/config.yaml health."),
	)
	addTool(doctorTool, func(ctx context.Context, req mcplib.CallToolRequest, rootDir string) (*mcplib.CallToolResult, error) {
		return jsonToolResult(gate.RunDoctor(ctx, rootDir)), nil
	})

	// 2. loop_verify
	verifyTool := mcplib.NewTool(
		"loop_verify",
		mcplib.WithDescription("Run anti-cheat protected-file check, multi-stage gates (unit/mock/smoke/e2e), patch-loop rollback, and return VerifyResult JSON."),
		mcplib.WithString("task_name", mcplib.Required(), mcplib.Description("Task identifier for state tracking")),
		mcplib.WithString("stage", mcplib.Description("Optional specific stage name (defaults to current active pipeline stage)")),
	)
	addTool(verifyTool, func(ctx context.Context, req mcplib.CallToolRequest, rootDir string) (*mcplib.CallToolResult, error) {
		taskName := strings.TrimSpace(req.GetString("task_name", ""))
		if taskName == "" {
			taskName = "default"
		}
		stageName := strings.TrimSpace(req.GetString("stage", ""))
		res, err := gate.VerifyTask(ctx, rootDir, taskName, stageName)
		if err != nil {
			return mcplib.NewToolResultError(fmt.Sprintf("verify failed: %v", err)), nil
		}
		resp, err := buildVerifyToolResponse(ctx, rootDir, taskName, res)
		if err != nil {
			return mcplib.NewToolResultError(fmt.Sprintf("update breaker state: %v", err)), nil
		}
		return jsonToolResult(resp), nil
	})

	// 3. loop_report
	reportTool := mcplib.NewTool(
		"loop_report",
		mcplib.WithDescription("Generate deterministic completion and human-decision REPORT.md (facts only, no suggested solutions)."),
		mcplib.WithString("task_name", mcplib.Required(), mcplib.Description("Task identifier")),
	)
	addTool(reportTool, func(ctx context.Context, req mcplib.CallToolRequest, rootDir string) (*mcplib.CallToolResult, error) {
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

	// 3. loop_start
	startTool := mcplib.NewTool(
		"loop_start",
		mcplib.WithDescription("Create an isolated git worktree in the configured directory on branch loop/<task>."),
		mcplib.WithString("task_name", mcplib.Required(), mcplib.Description("Task identifier")),
	)
	addTool(startTool, func(ctx context.Context, req mcplib.CallToolRequest, rootDir string) (*mcplib.CallToolResult, error) {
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

	// 4. loop_cleanup
	cleanupTool := mcplib.NewTool(
		"loop_cleanup",
		mcplib.WithDescription("Merge optional loop/<task> branch and remove worktree."),
		mcplib.WithString("task_name", mcplib.Required(), mcplib.Description("Task identifier")),
		mcplib.WithBoolean("merge", mcplib.Description("Merge loop/<task> into current branch before cleanup")),
		mcplib.WithBoolean("force", mcplib.Description("Force removal of unmerged worktree and branch")),
	)
	addTool(cleanupTool, func(ctx context.Context, req mcplib.CallToolRequest, rootDir string) (*mcplib.CallToolResult, error) {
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

	// Prompt: loop_workflow
	wfPrompt := mcplib.NewPrompt(
		"loop_workflow",
		mcplib.WithPromptDescription("Session instructions injecting zero-interruption rules and user AGENTS.md."),
		mcplib.WithArgument("agents_file", mcplib.ArgumentDescription("Optional path to user-provided AGENTS.md or agent.md")),
	)
	if rootDir == "" {
		mcplib.WithArgument("project_dir", mcplib.ArgumentDescription(projectDescription))(&wfPrompt)
	}
	s.AddPrompt(wfPrompt, func(ctx context.Context, req mcplib.GetPromptRequest) (*mcplib.GetPromptResult, error) {
		dir, err := resolve.directory(ctx, req.Params.Arguments["project_dir"])
		if err != nil {
			return nil, err
		}
		agents := req.Params.Arguments["agents_file"]
		if agents != "" && !filepath.IsAbs(agents) {
			agents = filepath.Join(dir, agents)
		}
		promptText, err := buildWorkflowPrompt(dir, agents)
		if err != nil {
			return nil, err
		}
		if rootDir == "" {
			promptText += fmt.Sprintf("\n- 每次调用 Looper 工具均传入原项目 project_dir=%q。启动任务后只在返回的 worktree_path 中修改代码。", dir)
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
// All server error logs are strictly routed to os.Stderr to keep stdout pure JSON-RPC.
func ServeStdio(rootDir string) error {
	info := NewServer(rootDir)
	return server.ServeStdio(
		info.Server,
		server.WithErrorLogger(stdlog.New(os.Stderr, "", stdlog.LstdFlags)),
	)
}

func resolveWorkDir(ctx context.Context, rootDir, taskName string) string {
	gm := sandbox.NewGitManager(rootDir)
	if wt, err := gm.FindWorktree(ctx, taskName); err == nil && wt != "" {
		return wt
	}
	return rootDir
}

func buildVerifyToolResponse(ctx context.Context, rootDir, taskName string, res *gate.VerifyResult) (*verifyToolResponse, error) {
	workDir := resolveWorkDir(ctx, rootDir, taskName)
	ev, err := state.Load(workDir, taskName)
	if err != nil {
		return nil, err
	}

	cb := loop.NewCircuitBreakerFromState(ev.BreakerState)
	bState := cb.Record(res.ErrorTail, len(res.ViolatedFiles) > 0, res.Passed)

	resCopy := *res
	if bState.Tripped && resCopy.Decision == gate.DecisionRetry {
		resCopy.Decision = gate.DecisionStopCircuitBreaker
		if resCopy.ActionableAdvice == "" {
			resCopy.ActionableAdvice = bState.Reason
		} else {
			resCopy.ActionableAdvice = resCopy.ActionableAdvice + "\n" + bState.Reason
		}
	}

	currentPhase := resCopy.Stage
	if (resCopy.Decision == gate.DecisionStagePassed || resCopy.Decision == gate.DecisionStageRolledBack) && resCopy.NextStage != "" {
		currentPhase = resCopy.NextStage
	}
	ev.BreakerState = &bState
	if currentPhase != "" {
		ev.CurrentPhase = currentPhase
	}
	if err := state.Save(workDir, taskName, ev); err != nil {
		return nil, err
	}

	circuitStatus := bState.Status
	if circuitStatus == "" {
		circuitStatus = loop.BreakerStatusOK
	}
	return &verifyToolResponse{
		VerifyResult:    &resCopy,
		CurrentPhase:    currentPhase,
		PhaseTransition: formatPhaseTransition(&resCopy, bState),
		CircuitStatus:   circuitStatus,
		BreakerState:    &bState,
	}, nil
}

func formatPhaseTransition(res *gate.VerifyResult, bState state.BreakerState) string {
	if bState.Tripped {
		return fmt.Sprintf("HALT_PHASE: %s (%s); stop retrying and call loop_report", res.Stage, loop.BreakerStatusTripped)
	}
	switch res.Decision {
	case gate.DecisionPass:
		return "ALL_PHASES_COMPLETE: all verification stages passed; ready for loop_report or loop_cleanup"
	case gate.DecisionStagePassed:
		if res.NextStage != "" {
			return fmt.Sprintf("ADVANCE_PHASE: %s -> %s", res.Stage, res.NextStage)
		}
		return fmt.Sprintf("ADVANCE_PHASE: %s completed", res.Stage)
	case gate.DecisionStageRolledBack:
		if res.NextStage != "" {
			return fmt.Sprintf("ROLLBACK_AND_ADVANCE_PHASE: %s -> %s", res.Stage, res.NextStage)
		}
		return fmt.Sprintf("ROLLBACK_AND_ADVANCE_PHASE: %s rolled back", res.Stage)
	case gate.DecisionStopCircuitBreaker, gate.DecisionStopMaxRounds:
		return fmt.Sprintf("HALT_PHASE: %s (%s); call loop_report for human decision", res.Stage, res.Decision)
	default:
		return fmt.Sprintf("STAY_PHASE: %s (round %d)", res.Stage, res.Round)
	}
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
	sb.WriteString("\n\n- 每次代码修改后调用 loop_verify(task_name) 推进当前阶段门禁；依据返回的 circuit_status 与 phase_transition 决定下一步：收到 RETRY 且 circuit_status=OK 则继续修复，收到 STAGE_PASSED 或 STAGE_ROLLED_BACK 则按 phase_transition 切换下一阶段，收到 PASS、STOP_* 或 CIRCUIT_TRIPPED 时立即停止并调用 loop_report(task_name) 查看交付报告。")
	return sb.String(), nil
}
