package cmd

import (
	"fmt"
	"os"
	"os/signal"
	"strings"

	"github.com/spf13/cobra"

	"github.com/artisticbones/workflows/internal/runlog"
	"github.com/artisticbones/workflows/pkg/adapter"
	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/dag"
	"github.com/artisticbones/workflows/pkg/gate"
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
			bpPath = resolveBlueprintPath(cmd, rootDir, bpPath)
			var failFastPtr *bool
			if cmd.Flags().Changed("fail-fast") {
				ff := runFailFast
				failFastPtr = &ff
			}
			return runBlueprintFile(ctx, rootDir, bpPath, blueprintRunOptions{
				AgentName: runAgent,
				FailFast:  failFastPtr,
			})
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
		if err := cfg.Gates.ValidateRequiredDocs(rootDir); err != nil {
			return err
		}
		bp, err := dag.FromTaskConfig(taskName, cfg)
		if err != nil {
			return err
		}
		scheduler := dag.NewScheduler(dag.Options{
			RootDir:     rootDir,
			WorktreeDir: cfg.Sandbox.WorktreeDir,
			SingleTask:  true,
			Config:      cfg,
			AgentName:   runAgent,
			AgentRunner: adapter.NewRunner(cfg),
			Logger:      logger,
		})
		if _, err := scheduler.Run(ctx, bp); err != nil {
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
	runCmd.Flags().StringVar(&runBlueprint, "blueprint", "", "Path to BLUEPRINT.yaml for DAG concurrent scheduling (prefer: looper blueprint run <path>)")
	runCmd.Flags().BoolVar(&runFailFast, "fail-fast", true, "Cancel unrelated running DAG nodes when a node fails (set --fail-fast=false to continue independent nodes)")
	rootCmd.AddCommand(runCmd)
}
