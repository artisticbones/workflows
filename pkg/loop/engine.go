// Package loop orchestrates headless outer-loop multi-stage execution inside an isolated worktree.
package loop

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"

	"github.com/artisticbones/workflows/pkg/adapter"
	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/gate"
	"github.com/artisticbones/workflows/pkg/sandbox"
	"github.com/artisticbones/workflows/pkg/state"
)

// Options configures one outer-loop execution.
type Options struct {
	RootDir   string
	TaskName  string
	AgentName string
	Logger    log.Logger
}

// Run executes the multi-stage verify -> patch-loop rollback -> agent fix outer loop.
func Run(ctx context.Context, opts Options) error {
	logger := opts.Logger
	if logger == nil {
		logger = log.NewNopLogger()
	}

	cfg, err := config.Load(opts.RootDir)
	if err != nil {
		return err
	}
	if err := cfg.Gates.ValidateRequiredDocs(opts.RootDir); err != nil {
		return err
	}

	sb := sandbox.NewGitManager(opts.RootDir)
	wtPath := sb.WorktreePath(opts.TaskName)
	if _, err := os.Stat(wtPath); os.IsNotExist(err) {
		wtPath, err = gate.StartTask(ctx, opts.RootDir, opts.TaskName)
		if err != nil {
			return err
		}
	} else if err != nil {
		return fmt.Errorf("stat worktree %s: %w", wtPath, err)
	}

	runner := gate.NewGateRunner(wtPath, cfg, sb)
	agentRunner := adapter.NewRunner(cfg)

	for {
		res, err := runner.Verify(ctx, opts.TaskName)
		if err != nil {
			return err
		}
		_ = level.Info(logger).Log(
			"msg", "stage verified",
			"task", opts.TaskName,
			"stage", res.Stage,
			"round", res.Round,
			"decision", res.Decision,
			"failures", res.FailureCount,
			"rolled_back", res.RolledBack,
		)

		switch res.Decision {
		case gate.DecisionPass:
			return nil
		case gate.DecisionStagePassed, gate.DecisionStageRolledBack:
			continue
		case gate.DecisionStopCircuitBreaker, gate.DecisionStopMaxRounds:
			return fmt.Errorf("stopped at stage %s with %s; see report: %s", res.Stage, res.Decision, res.ReportFile)
		}

		promptFile := state.PromptPath(wtPath, opts.TaskName, res.Round)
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

		if _, err := agentRunner.Execute(ctx, opts.AgentName, wtPath, promptFile); err != nil {
			_ = level.Warn(logger).Log("msg", "agent execution returned error", "stage", res.Stage, "err", err)
		}
	}
}
