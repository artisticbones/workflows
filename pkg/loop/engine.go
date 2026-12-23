// Package loop orchestrates headless outer-loop multi-stage execution inside an isolated worktree.
package loop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"

	"github.com/artisticbones/workflows/internal/runlog"
	"github.com/artisticbones/workflows/pkg/adapter"
	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/gate"
	"github.com/artisticbones/workflows/pkg/sandbox"
	"github.com/artisticbones/workflows/pkg/state"
)

const resumeNoticeHeader = "## Resume Notice\nPrevious agent execution was interrupted before finishing. Inspect existing changes in this worktree and continue completing the fix.\n\n"

// AgentExecutor invokes a coding agent inside a task worktree with a prompt file.
type AgentExecutor interface {
	Execute(ctx context.Context, agentName, workDir, promptFile string) (string, error)
}

// Options configures one outer-loop execution.
type Options struct {
	RootDir   string
	TaskName  string
	AgentName string
	Logger    log.Logger
	// AgentRunner optionally overrides the default adapter.Runner.
	AgentRunner AgentExecutor
}

type loopRunner struct {
	logger      log.Logger
	cfg         *config.Config
	agentRunner AgentExecutor
	wtPath      string
	opts        Options
}

// Run executes the multi-stage verify -> patch-loop rollback -> agent fix outer loop.
func Run(ctx context.Context, opts Options) error {
	logger := opts.Logger
	if logger == nil {
		logger = runlog.From(ctx)
	}
	ctx = runlog.WithLogger(ctx, logger)

	cfg, err := config.Load(opts.RootDir)
	if err != nil {
		return err
	}
	if err := cfg.Gates.ValidateRequiredDocs(opts.RootDir); err != nil {
		return err
	}

	sb := sandbox.NewGitManager(opts.RootDir)
	sb.WorktreeDir = cfg.Sandbox.WorktreeDir
	wtPath, err := sb.FindWorktree(ctx, opts.TaskName)
	if err != nil {
		return err
	}
	reused := wtPath != ""
	if !reused {
		wtPath, err = gate.StartTask(ctx, opts.RootDir, opts.TaskName)
		if err != nil {
			return err
		}
	}

	_ = level.Info(logger).Log("msg", "worktree ready", "task", opts.TaskName, "worktree", wtPath, "reused", reused)
	gateRunner := gate.NewGateRunner(wtPath, cfg, sb)
	agentRunner := opts.AgentRunner
	if agentRunner == nil {
		agentRunner = adapter.NewRunner(cfg)
	}
	lr := &loopRunner{
		logger:      logger,
		cfg:         cfg,
		agentRunner: agentRunner,
		wtPath:      wtPath,
		opts:        opts,
	}

	if err := lr.resumeInterruptedAgent(ctx); err != nil {
		return err
	}

	for {
		res, err := gateRunner.Verify(ctx, opts.TaskName)
		if err != nil {
			return err
		}

		switch res.Decision {
		case gate.DecisionPass:
			return nil
		case gate.DecisionStagePassed, gate.DecisionStageRolledBack:
			continue
		case gate.DecisionStopCircuitBreaker, gate.DecisionStopMaxRounds:
			return fmt.Errorf("stopped at stage %s with %s (%s), see report %s", res.Stage, res.Decision, res.ActionableAdvice, res.ReportFile)
		}

		promptFile := state.PromptPath(wtPath, opts.TaskName, res.TaskRound)
		if err := os.MkdirAll(filepath.Dir(promptFile), 0o755); err != nil {
			return fmt.Errorf("mkdir prompt dir: %w", err)
		}
		instructions, err := config.BuildSessionInstructions(wtPath, "")
		if err != nil {
			return err
		}
		promptContent := fmt.Sprintf("# Fix Stage %s Errors (Round %d)\n\n%s%s\n\n%s\n\n## Error Tail\n```text\n%s\n```\n",
			res.Stage, res.Round, instructions, cfg.Gates.FormatRequiredDocsSection(), res.ActionableAdvice, res.ErrorTail)
		if err := os.WriteFile(promptFile, []byte(promptContent), 0o644); err != nil {
			return fmt.Errorf("write prompt file: %w", err)
		}

		agentName := resolveAgentName(opts.AgentName, cfg.Agents.Default)
		if err := lr.executeAgentOrPause(ctx, state.ResumeState{
			Agent:      agentName,
			Stage:      res.Stage,
			Round:      res.Round,
			PromptFile: promptFile,
		}); err != nil {
			return err
		}
	}
}

func (lr *loopRunner) resumeInterruptedAgent(ctx context.Context) error {
	ev, err := state.Load(lr.wtPath, lr.opts.TaskName)
	if err != nil {
		return fmt.Errorf("load state for resume check: %w", err)
	}
	if ev.PendingResume == nil {
		return nil
	}

	pending := *ev.PendingResume
	pending.Agent = resolveAgentName(lr.opts.AgentName, pending.Agent)
	if pending.Agent == "" {
		pending.Agent = lr.cfg.Agents.Default
	}

	if _, statErr := os.Stat(pending.PromptFile); statErr != nil {
		return fmt.Errorf("resume prompt file %s missing (worktree %s): %w", pending.PromptFile, lr.wtPath, statErr)
	}
	rawPrompt, err := os.ReadFile(pending.PromptFile)
	if err != nil {
		return fmt.Errorf("read resume prompt file %s: %w", pending.PromptFile, err)
	}
	if !strings.HasPrefix(string(rawPrompt), resumeNoticeHeader) {
		if err := os.WriteFile(pending.PromptFile, []byte(resumeNoticeHeader+string(rawPrompt)), 0o644); err != nil {
			return fmt.Errorf("update resume prompt file %s: %w", pending.PromptFile, err)
		}
	}

	_ = level.Info(lr.logger).Log(
		"msg", "resuming interrupted agent round",
		"task", lr.opts.TaskName,
		"agent", pending.Agent,
		"stage", pending.Stage,
		"round", pending.Round,
		"worktree", lr.wtPath,
	)

	if err := lr.executeAgentOrPause(ctx, pending); err != nil {
		return err
	}

	freshEv, err := state.Load(lr.wtPath, lr.opts.TaskName)
	if err != nil {
		return fmt.Errorf("reload state to clear pending resume: %w", err)
	}
	freshEv.PendingResume = nil
	if err := state.Save(lr.wtPath, lr.opts.TaskName, freshEv); err != nil {
		return fmt.Errorf("clear pending resume state: %w", err)
	}
	return nil
}

func (lr *loopRunner) executeAgentOrPause(ctx context.Context, run state.ResumeState) error {
	agentCtx, activity := runlog.WithActivity(ctx)
	probe := sandbox.AgentProgressProbe(ctx, lr.wtPath, activity)
	finish := runlog.StartWithProbe(agentCtx, "agent", probe, "task", lr.opts.TaskName, "agent", run.Agent, "stage", run.Stage, "round", run.Round)
	_, err := lr.agentRunner.Execute(agentCtx, run.Agent, lr.wtPath, run.PromptFile)
	finish(err)
	if err == nil {
		return nil
	}

	ev, loadErr := state.Load(lr.wtPath, lr.opts.TaskName)
	if loadErr != nil {
		return fmt.Errorf("agent %q failed (%w) and failed to load state: %v", run.Agent, err, loadErr)
	}
	run.Reason = err.Error()
	ev.PendingResume = &run
	if saveErr := state.Save(lr.wtPath, lr.opts.TaskName, ev); saveErr != nil {
		return fmt.Errorf("agent %q failed (%w) and failed to save resume state: %v", run.Agent, err, saveErr)
	}

	kind := "failed"
	if errors.Is(err, context.DeadlineExceeded) {
		kind = "timed out"
	}
	_ = level.Warn(lr.logger).Log(
		"msg", "pausing loop after agent error; worktree preserved",
		"task", lr.opts.TaskName,
		"agent", run.Agent,
		"stage", run.Stage,
		"round", run.Round,
		"worktree", lr.wtPath,
		"reason", kind,
	)
	return fmt.Errorf("paused: agent %q %s at stage %q round %d (worktree preserved at %s); re-run `looper run %s` to resume: %w",
		run.Agent, kind, run.Stage, run.Round, lr.wtPath, lr.opts.TaskName, err)
}

func resolveAgentName(preferred, fallback string) string {
	if strings.TrimSpace(preferred) != "" {
		return preferred
	}
	return fallback
}
