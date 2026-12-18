package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-kit/log"
	"github.com/spf13/cobra"

	"github.com/artisticbones/workflows/pkg/adapter"
	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/dag"
	"github.com/artisticbones/workflows/pkg/loop"
)

var (
	runAgent     string
	runBlueprint string
)

var runCmd = &cobra.Command{
	Use:   "run [task]",
	Short: "Run headless outer-loop or a BLUEPRINT.yaml DAG inside isolated git worktrees",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		logger := log.NewLogfmtLogger(log.NewSyncWriter(os.Stderr))
		rootDir := workingDir()

		if bpPath := strings.TrimSpace(runBlueprint); bpPath != "" {
			if len(args) > 0 {
				return fmt.Errorf("cannot pass positional <task> together with --blueprint")
			}
			if !filepath.IsAbs(bpPath) {
				if _, statErr := os.Stat(bpPath); os.IsNotExist(statErr) {
					bpPath = filepath.Join(rootDir, bpPath)
				}
			}
			bp, err := dag.LoadBlueprint(bpPath)
			if err != nil {
				return err
			}
			cfg, cfgErr := config.LoadOptional(rootDir)
			if cfgErr != nil {
				return cfgErr
			}
			if cfg == nil {
				cfg = config.DefaultConfig()
			}
			agentRunner := dag.AgentExecutor(adapter.NewRunner(cfg))
			var wtDir string
			if cfg != nil {
				wtDir = cfg.Sandbox.WorktreeDir
			}
			scheduler := dag.NewScheduler(dag.Options{
				RootDir:     rootDir,
				WorktreeDir: wtDir,
				Config:      cfg,
				AgentName:   runAgent,
				AgentRunner: agentRunner,
				Logger:      logger,
			})
			res, err := scheduler.Run(cmd.Context(), bp)
			if err != nil {
				return err
			}
			fmt.Printf("[looper run] Blueprint %q PASS! Completed %d nodes (max concurrency: %d)\n",
				bp.Name, len(res.Nodes), res.MaxObservedConcurrency)
			return nil
		}

		if len(args) != 1 {
			return fmt.Errorf("accepts 1 arg(s), received %d (or specify --blueprint <path>)", len(args))
		}
		taskName := args[0]
		if err := loop.Run(cmd.Context(), loop.Options{
			RootDir:   rootDir,
			TaskName:  taskName,
			AgentName: runAgent,
			Logger:    logger,
		}); err != nil {
			return err
		}
		fmt.Printf("[looper run] PASS! Merge with: looper cleanup %s --merge\n", taskName)
		return nil
	},
}

func init() {
	runCmd.Flags().StringVar(&runAgent, "agent", "", "Agent CLI to invoke (claude, gemini, codex)")
	runCmd.Flags().StringVar(&runBlueprint, "blueprint", "", "Path to BLUEPRINT.yaml for DAG concurrent scheduling")
	rootCmd.AddCommand(runCmd)
}
