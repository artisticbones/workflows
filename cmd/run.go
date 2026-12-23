package cmd

import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/artisticbones/workflows/internal/runlog"
	"github.com/artisticbones/workflows/pkg/adapter"
	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/dag"
	"github.com/artisticbones/workflows/pkg/gate"
	"github.com/artisticbones/workflows/pkg/loop"
)

var (
	runAgent     string
	runBlueprint string
	runFailFast  bool
)

var runCmd = &cobra.Command{
	Use:   "run [task]",
	Short: "Run headless outer-loop or a BLUEPRINT.yaml DAG inside isolated git worktrees",
	Args:  cobra.MaximumNArgs(1),
	RunE: logged(func(cmd *cobra.Command, args []string) error {
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
		defer stop()
		logger := runlog.From(ctx)
		rootDir := workingDir()

		if bpPath := strings.TrimSpace(runBlueprint); bpPath != "" {
			if len(args) > 0 {
				return fmt.Errorf("cannot pass positional <task> together with --blueprint")
			}
			if !filepath.IsAbs(bpPath) {
				if cmd.Flags().Changed("dir") {
					candidate := filepath.Join(rootDir, bpPath)
					if _, statErr := os.Stat(candidate); statErr == nil || os.IsNotExist(statErr) {
						if statErr == nil {
							bpPath = candidate
						} else if _, cwdErr := os.Stat(bpPath); os.IsNotExist(cwdErr) {
							bpPath = candidate
						}
					}
				} else if _, statErr := os.Stat(bpPath); os.IsNotExist(statErr) {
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
			if err := preflightAgentCLI(rootDir, cfg, runAgent); err != nil {
				return err
			}
			opts := dag.Options{
				RootDir:     rootDir,
				WorktreeDir: cfg.Sandbox.WorktreeDir,
				Config:      cfg,
				AgentName:   runAgent,
				AgentRunner: adapter.NewRunner(cfg),
				Logger:      logger,
			}
			if cmd.Flags().Changed("fail-fast") {
				ff := runFailFast
				opts.FailFast = &ff
			}
			scheduler := dag.NewScheduler(opts)
			res, err := scheduler.Run(ctx, bp)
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
		cfg, err := config.Load(rootDir)
		if err != nil {
			return err
		}
		if err := preflightAgentCLI(rootDir, cfg, runAgent); err != nil {
			return err
		}
		if err := loop.Run(ctx, loop.Options{
			RootDir:   rootDir,
			TaskName:  taskName,
			AgentName: runAgent,
			Logger:    logger,
		}); err != nil {
			return err
		}
		fmt.Printf("[looper run] PASS! Merge with: looper cleanup %s --merge\n", taskName)
		return nil
	}),
}

func preflightAgentCLI(rootDir string, cfg *config.Config, agentName string) error {
	resolved, bin, alts, err := gate.CheckAgentExecutable(rootDir, cfg, agentName)
	if err == nil {
		return nil
	}
	if len(alts) > 0 {
		return fmt.Errorf("agent %q (%q) is not executable: %w (installed alternatives: %s; pass --agent <name> or update agents.default)",
			resolved, bin, err, strings.Join(alts, ", "))
	}
	return fmt.Errorf("agent %q (%q) is not executable: %w (pass --agent <name> or update agents.default)", resolved, bin, err)
}

func init() {
	runCmd.Flags().StringVar(&runAgent, "agent", "", "Agent CLI to invoke (claude, gemini, codex, agy / antigravity)")
	runCmd.Flags().StringVar(&runBlueprint, "blueprint", "", "Path to BLUEPRINT.yaml for DAG concurrent scheduling")
	runCmd.Flags().BoolVar(&runFailFast, "fail-fast", true, "Cancel unrelated running DAG nodes when a node fails (set --fail-fast=false to continue independent nodes)")
	rootCmd.AddCommand(runCmd)
}
