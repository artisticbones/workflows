package cmd

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/artisticbones/workflows/internal/adapter"
	"github.com/artisticbones/workflows/internal/config"
	"github.com/artisticbones/workflows/internal/gate"
	"github.com/artisticbones/workflows/internal/sandbox"
	"github.com/artisticbones/workflows/internal/state"
	"github.com/spf13/cobra"
)

var runAgent string

var runCmd = &cobra.Command{
	Use:   "run <task>",
	Short: "Run headless outer-loop inside an isolated git worktree",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		taskName := args[0]
		rootDir := workingDir()
		cfg, err := config.Load(rootDir)
		if err != nil {
			return err
		}

		sb := sandbox.NewGitManager(rootDir)
		wtPath := sb.WorktreePath(taskName)
		if _, err := os.Stat(wtPath); os.IsNotExist(err) {
			wtPath, err = sb.Create(cmd.Context(), taskName)
			if err != nil {
				return err
			}
		}

		runner := gate.NewGateRunner(wtPath, cfg, sb)
		agentRunner := adapter.NewRunner(cfg)
		bestFails := -1

		for {
			res, err := runner.Verify(cmd.Context(), taskName)
			if err != nil {
				return err
			}
			fmt.Printf("[looper run] Round=%d Decision=%s Failures=%d\n", res.Round, res.Decision, res.FailureCount)

			if res.Decision == gate.DecisionPass {
				_ = sb.Checkpoint(cmd.Context(), wtPath, fmt.Sprintf("loop: passed at round %d", res.Round))
				fmt.Printf("[looper run] PASS! Merge with: looper cleanup %s --merge\n", taskName)
				return nil
			}
			if res.Decision == gate.DecisionStopCircuitBreaker || res.Decision == gate.DecisionStopMaxRounds {
				return fmt.Errorf("stopped with %s; check .loop/state/%s/evidence.json", res.Decision, taskName)
			}

			if cfg.CircuitBreaker.RollbackOnRegression && bestFails >= 0 && res.FailureCount > bestFails {
				fmt.Printf("[looper run] Regression detected (%d > %d), rolling back...\n", res.FailureCount, bestFails)
				if err := sb.RollbackToHead(cmd.Context(), wtPath); err == nil {
					_ = state.MarkLastRolledBack(wtPath, taskName)
				}
			} else {
				bestFails = res.FailureCount
				_ = sb.Checkpoint(cmd.Context(), wtPath, fmt.Sprintf("loop: checkpoint round %d", res.Round))
			}

			promptFile := filepath.Join(wtPath, ".loop", "state", taskName, fmt.Sprintf("prompt_%d.md", res.Round))
			_ = os.MkdirAll(filepath.Dir(promptFile), 0o755)
			promptContent := fmt.Sprintf("# Fix Errors (Round %d)\n\n## 会话执行指令\n- 不要向用户提问。\n- 每个任务的实施都要沿用代码本身风格。\n- 改动范围采用最小改动原则，非必要不增加无谓的抽象实体。\n- 只关心本身分配到的任务。\n\n%s\n\n## Error Tail\n```text\n%s\n```\n", res.Round, res.ActionableAdvice, res.ErrorTail)
			if err := os.WriteFile(promptFile, []byte(promptContent), 0o644); err != nil {
				return err
			}

			if _, err := agentRunner.Execute(cmd.Context(), runAgent, wtPath, promptFile); err != nil {
				fmt.Printf("[looper run] Agent execution warning: %v\n", err)
			}
		}
	},
}

func init() {
	runCmd.Flags().StringVar(&runAgent, "agent", "", "Agent CLI to invoke (claude, gemini, codex, aider)")
	rootCmd.AddCommand(runCmd)
}
