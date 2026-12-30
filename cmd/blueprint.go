package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/artisticbones/workflows/internal/runlog"
	"github.com/artisticbones/workflows/pkg/adapter"
	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/dag"
	"github.com/artisticbones/workflows/pkg/sandbox"
)

var (
	bpInitTemplate      string
	bpInitLang          string
	bpInitName          string
	bpInitForce         bool
	bpInitListTemplates bool

	bpValidateJSON bool

	bpPlanMaxConcurrency int
	bpPlanJSON           bool

	bpRunAgent          string
	bpRunMaxConcurrency int
	bpRunFailFast       bool
	bpRunMergePolicy    string
	bpRunStateDir       string

	bpStatusStateDir string
	bpStatusJSON     bool

	bpResumeAgent          string
	bpResumeMaxConcurrency int
	bpResumeStateDir       string

	bpCleanupMerge    bool
	bpCleanupForce    bool
	bpCleanupStateDir string

	bpGraphFormat         string
	bpGraphJSON           bool
	bpGraphStateDir       string
	bpGraphMaxConcurrency int
	bpGraphWatch          time.Duration
)

var blueprintCmd = &cobra.Command{
	Use:   "blueprint",
	Short: "Author, validate, plan, run, resume, inspect, and clean up Blueprint DAG workflows",
}

var blueprintInitCmd = &cobra.Command{
	Use:   "init [path]",
	Short: "Generate a Blueprint YAML from a built-in template",
	Args:  cobra.MaximumNArgs(1),
	RunE: logged(func(cmd *cobra.Command, args []string) error {
		if bpInitListTemplates {
			templates := dag.ListTemplates()
			for _, t := range templates {
				fmt.Printf("%-18s %s\n", t.Name, t.Description)
			}
			return nil
		}
		rootDir := workingDir()
		outPath := filepath.Join(rootDir, "BLUEPRINT.yaml")
		if len(args) == 1 {
			outPath = resolveBlueprintPath(cmd, rootDir, args[0])
		}
		if _, err := os.Stat(outPath); err == nil && !bpInitForce {
			return fmt.Errorf("blueprint file already exists: %s (use --force to overwrite)", outPath)
		}
		lang := strings.TrimSpace(bpInitLang)
		if lang == "" || lang == "auto" {
			lang = config.DetectLanguage(rootDir)
		}
		name := strings.TrimSpace(bpInitName)
		if name == "" {
			name = filepath.Base(rootDir)
		}
		raw, err := dag.RenderTemplate(bpInitTemplate, name, lang)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
			return fmt.Errorf("mkdir blueprint dir: %w", err)
		}
		if err := dag.WriteFileAtomic(outPath, raw, 0o644); err != nil {
			return fmt.Errorf("write blueprint %s: %w", outPath, err)
		}
		fmt.Printf("[looper blueprint init] Created %s (template=%s, lang=%s)\n", outPath, bpInitTemplate, lang)
		return nil
	}),
}

var blueprintValidateCmd = &cobra.Command{
	Use:   "validate <path>",
	Short: "Validate a Blueprint YAML schema, dependencies, cycles, and runnable requirements",
	Args:  cobra.ExactArgs(1),
	RunE: logged(func(cmd *cobra.Command, args []string) error {
		rootDir := workingDir()
		bpPath := resolveBlueprintPath(cmd, rootDir, args[0])
		bp, err := dag.LoadBlueprint(bpPath)
		if err != nil {
			return err
		}
		if err := bp.ValidateRunnable(); err != nil {
			return err
		}
		nodes, err := dag.TopoSort(bp)
		if err != nil {
			return err
		}
		if len(bp.RequiredDocs) > 0 {
			if err := (config.GatesConfig{RequiredDocs: bp.RequiredDocs}).ValidateRequiredDocs(rootDir); err != nil {
				return err
			}
		}
		if strings.TrimSpace(bp.BaseBranch) != "" {
			sb := sandbox.NewGitManager(rootDir)
			if err := sb.CheckBaseBranch(cmd.Context(), bp.BaseBranch); err != nil {
				return err
			}
		}
		cfg, cfgErr := config.LoadOptional(rootDir)
		if cfgErr != nil {
			return cfgErr
		}
		if cfg != nil && cfg.Gates.ProtectNewFiles {
			for _, node := range bp.Nodes {
				if err := dag.CheckProtectedNewTestDeadlock(rootDir, node, cfg); err != nil {
					return err
				}
			}
		}
		if bpValidateJSON {
			order := make([]string, len(nodes))
			for i, n := range nodes {
				order[i] = n.ID
			}
			return printJSON(map[string]any{
				"valid":        true,
				"name":         bp.Name,
				"merge_policy": bp.EffectiveMergePolicy(),
				"nodes":        len(bp.Nodes),
				"order":        order,
			})
		}
		fmt.Printf("[looper blueprint validate] OK: %s (%d nodes, merge_policy=%s)\n",
			bp.Name, len(bp.Nodes), bp.EffectiveMergePolicy())
		return nil
	}),
}

var blueprintPlanCmd = &cobra.Command{
	Use:   "plan <path>",
	Short: "Preview topological order, concurrent dispatch waves, and write-set serialization pairs",
	Args:  cobra.ExactArgs(1),
	RunE: logged(func(cmd *cobra.Command, args []string) error {
		rootDir := workingDir()
		bpPath := resolveBlueprintPath(cmd, rootDir, args[0])
		bp, err := dag.LoadBlueprint(bpPath)
		if err != nil {
			return err
		}
		plan, err := dag.Plan(bp, bpPlanMaxConcurrency)
		if err != nil {
			return err
		}
		cfg, cfgErr := config.LoadOptional(rootDir)
		if cfgErr != nil {
			return cfgErr
		}
		plan.Warnings = dag.PreflightWarnings(rootDir, bp, cfg)
		if bpPlanJSON {
			return printJSON(plan)
		}
		fmt.Printf("Blueprint: %s (merge_policy=%s, max_concurrency=%d)\n", plan.Name, plan.MergePolicy, plan.MaxConcurrency)
		for _, w := range plan.Waves {
			fmt.Printf("  Wave %d: %s\n", w.Wave, strings.Join(w.Nodes, ", "))
		}
		if len(plan.SerialConflicts) > 0 {
			fmt.Println("Serialized by write_set overlap:")
			for _, c := range plan.SerialConflicts {
				fmt.Printf("  - %s <-> %s\n", c.NodeA, c.NodeB)
			}
		}
		if len(plan.Warnings) > 0 {
			fmt.Println("Preflight warnings:")
			for _, warn := range plan.Warnings {
				fmt.Printf("  ! %s\n", warn)
			}
		}
		return nil
	}),
}

var blueprintRunCmd = &cobra.Command{
	Use:   "run <path>",
	Short: "Execute a Blueprint DAG inside isolated git worktrees",
	Args:  cobra.ExactArgs(1),
	RunE: logged(func(cmd *cobra.Command, args []string) error {
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
		defer stop()
		bpPath := resolveBlueprintPath(cmd, workingDir(), args[0])
		var failFastPtr *bool
		if cmd.Flags().Changed("fail-fast") {
			v := bpRunFailFast
			failFastPtr = &v
		}
		return runBlueprintFile(ctx, workingDir(), bpPath, blueprintRunOptions{
			AgentName:      bpRunAgent,
			MaxConcurrency: bpRunMaxConcurrency,
			FailFast:       failFastPtr,
			MergePolicy:    bpRunMergePolicy,
			StateDir:       bpRunStateDir,
		})
	}),
}

var blueprintStatusCmd = &cobra.Command{
	Use:   "status [name]",
	Short: "Show persisted status of one or all blueprint runs",
	Args:  cobra.MaximumNArgs(1),
	RunE: logged(func(cmd *cobra.Command, args []string) error {
		rootDir := workingDir()
		if len(args) == 1 {
			st, err := dag.LoadRunState(rootDir, bpStatusStateDir, args[0])
			if err != nil {
				return err
			}
			if bpStatusJSON {
				return printJSON(st)
			}
			printBlueprintRunState(st)
			return nil
		}
		states, err := dag.ListRunStates(rootDir, bpStatusStateDir)
		if err != nil {
			return err
		}
		if bpStatusJSON {
			return printJSON(states)
		}
		if len(states) == 0 {
			fmt.Printf("No blueprint runs found in %s\n", dag.ResolveStateDir(rootDir, bpStatusStateDir))
			return nil
		}
		for _, st := range states {
			printBlueprintRunState(st)
		}
		return nil
	}),
}

var blueprintResumeCmd = &cobra.Command{
	Use:   "resume <name>",
	Short: "Resume a paused or incomplete blueprint run using its persisted state",
	Args:  cobra.ExactArgs(1),
	RunE: logged(func(cmd *cobra.Command, args []string) error {
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
		defer stop()
		rootDir := workingDir()
		st, err := dag.LoadRunState(rootDir, bpResumeStateDir, args[0])
		if err != nil {
			return err
		}
		if strings.TrimSpace(st.BlueprintPath) == "" {
			return fmt.Errorf("blueprint run %q has no recorded blueprint_path to resume from", st.Name)
		}
		return runBlueprintFile(ctx, rootDir, st.BlueprintPath, blueprintRunOptions{
			AgentName:      bpResumeAgent,
			MaxConcurrency: bpResumeMaxConcurrency,
			FailFast:       st.FailFast,
			MergePolicy:    st.MergePolicy,
			StateDir:       bpResumeStateDir,
			Resume:         true,
		})
	}),
}

var blueprintCleanupCmd = &cobra.Command{
	Use:   "cleanup <name>",
	Short: "Optionally merge the integration branch loop/<name> and clean up blueprint state/worktrees",
	Args:  cobra.ExactArgs(1),
	RunE: logged(func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		rootDir := workingDir()
		name := args[0]
		st, err := dag.LoadRunState(rootDir, bpCleanupStateDir, name)
		if err != nil {
			return err
		}
		sb := sandbox.NewGitManager(rootDir)
		cfg, cfgErr := config.LoadOptional(rootDir)
		if cfgErr != nil {
			return cfgErr
		}
		if cfg != nil {
			sb.WorktreeDir = cfg.Sandbox.WorktreeDir
		}

		// Clean up any leftover node worktrees when forcing or after manual pause.
		for _, ns := range st.Nodes {
			if ns == nil || ns.TaskName == "" {
				continue
			}
			wt, findErr := sb.FindWorktree(ctx, ns.TaskName)
			if findErr != nil {
				return findErr
			}
			if wt != "" {
				if !bpCleanupForce && bpCleanupMerge {
					return fmt.Errorf("cannot merge blueprint %q while node %q still has active worktree at %s", name, ns.ID, wt)
				}
				if err := sb.Cleanup(ctx, ns.TaskName, false, bpCleanupForce); err != nil {
					return err
				}
			}
		}

		if st.IntegrationBranch != "" {
			exists, err := sb.BranchExists(ctx, st.IntegrationBranch)
			if err != nil {
				return err
			}
			if bpCleanupMerge {
				if st.Status != dag.BlueprintStatusPassed {
					return fmt.Errorf("merge blocked: blueprint %q status is %q (expected %q)", name, st.Status, dag.BlueprintStatusPassed)
				}
				if !exists {
					return fmt.Errorf("integration branch %s does not exist", st.IntegrationBranch)
				}
				if err := sb.CheckBaseBranch(ctx, st.BaseBranch); err != nil {
					return err
				}
				if err := sb.MergeBranch(ctx, st.IntegrationBranch, "Merge "+st.IntegrationBranch); err != nil {
					return err
				}
				if err := sb.DeleteBranch(ctx, st.IntegrationBranch, false); err != nil {
					return err
				}
				st.Status = dag.BlueprintStatusMerged
			} else if exists {
				if err := sb.DeleteBranch(ctx, st.IntegrationBranch, bpCleanupForce); err != nil {
					return err
				}
				st.Status = dag.BlueprintStatusCleaned
			} else {
				st.Status = dag.BlueprintStatusCleaned
			}
		} else {
			st.Status = dag.BlueprintStatusCleaned
		}

		if err := dag.SaveRunState(rootDir, bpCleanupStateDir, st); err != nil {
			return err
		}
		fmt.Printf("[looper blueprint cleanup] Blueprint %q status=%s\n", name, st.Status)
		return nil
	}),
}

type blueprintRunOptions struct {
	AgentName      string
	MaxConcurrency int
	FailFast       *bool
	MergePolicy    string
	StateDir       string
	Resume         bool
}

func runBlueprintFile(ctx context.Context, rootDir, bpPath string, opts blueprintRunOptions) error {
	logger := runlog.From(ctx)
	absBPPath, err := filepath.Abs(bpPath)
	if err != nil {
		return fmt.Errorf("resolve blueprint path %s: %w", bpPath, err)
	}
	bp, err := dag.LoadBlueprint(absBPPath)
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
	if err := preflightAgentCLI(rootDir, cfg, opts.AgentName); err != nil {
		return err
	}
	scheduler := dag.NewScheduler(dag.Options{
		RootDir:        rootDir,
		WorktreeDir:    cfg.Sandbox.WorktreeDir,
		MaxConcurrency: opts.MaxConcurrency,
		FailFast:       opts.FailFast,
		MergePolicy:    opts.MergePolicy,
		Resume:         opts.Resume,
		BlueprintPath:  absBPPath,
		StateDir:       opts.StateDir,
		Config:         cfg,
		AgentName:      opts.AgentName,
		AgentRunner:    adapter.NewRunner(cfg),
		Logger:         logger,
	})
	res, err := scheduler.Run(ctx, bp)
	if err != nil {
		return err
	}
	fmt.Printf("[looper run] Blueprint %q PASS! Completed %d nodes (max concurrency: %d)\n",
		bp.Name, len(res.Nodes), res.MaxObservedConcurrency)
	return nil
}

var blueprintGraphCmd = &cobra.Command{
	Use:   "graph <name|path>",
	Short: "Render a Blueprint's topology and live execution progress as ASCII, Mermaid, or JSON",
	Args:  cobra.ExactArgs(1),
	RunE: logged(func(cmd *cobra.Command, args []string) error {
		format, err := resolveGraphFormat(cmd, bpGraphFormat, bpGraphJSON)
		if err != nil {
			return err
		}
		if bpGraphWatch < 0 {
			return fmt.Errorf("invalid --watch duration %s: must be non-negative", bpGraphWatch)
		}
		if bpGraphWatch > 0 && format != dag.GraphFormatASCII {
			return fmt.Errorf("--watch is only supported with --format ascii")
		}

		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
		defer stop()
		rootDir := workingDir()
		target := args[0]

		renderOnce := func(refresh bool) (*dag.GraphView, error) {
			bp, st, loadErr := resolveBlueprintAndState(cmd, rootDir, bpGraphStateDir, target)
			if loadErr != nil {
				return nil, fmt.Errorf("load blueprint graph target %q: %w", target, loadErr)
			}
			view, buildErr := dag.BuildGraphView(bp, st, bpGraphMaxConcurrency)
			if buildErr != nil {
				return nil, fmt.Errorf("build blueprint graph %q: %w", target, buildErr)
			}
			out := cmd.OutOrStdout()
			switch format {
			case dag.GraphFormatJSON:
				b, marshalErr := json.MarshalIndent(view, "", "  ")
				if marshalErr != nil {
					return nil, fmt.Errorf("marshal graph json: %w", marshalErr)
				}
				_, err = fmt.Fprintln(out, string(b))
				return view, err
			case dag.GraphFormatMermaid:
				_, err = fmt.Fprint(out, dag.RenderGraphMermaid(view))
				return view, err
			default:
				if refresh {
					sep := "\n---\n"
					if isTerminalWriter(out) {
						sep = "\x1b[H\x1b[2J"
					}
					if _, err = fmt.Fprint(out, sep); err != nil {
						return view, fmt.Errorf("write graph frame separator: %w", err)
					}
				}
				_, err = fmt.Fprint(out, dag.RenderGraphASCII(view))
				return view, err
			}
		}

		// Do not clear screen on the initial frame so non-TTY output and immediate terminal states stay intact.
		view, err := renderOnce(false)
		if err != nil {
			return err
		}
		if bpGraphWatch == 0 || dag.IsTerminalBlueprintStatus(view.Status) {
			return nil
		}

		ticker := time.NewTicker(bpGraphWatch)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				next, renderErr := renderOnce(true)
				if renderErr != nil {
					return renderErr
				}
				if dag.IsTerminalBlueprintStatus(next.Status) {
					return nil
				}
			}
		}
	}),
}

func isTerminalWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		// Treat un-statable writers conservatively as non-interactive.
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

func resolveGraphFormat(cmd *cobra.Command, raw string, jsonFlag bool) (string, error) {
	format := strings.ToLower(strings.TrimSpace(raw))
	if format == "" {
		format = dag.GraphFormatASCII
	}
	if jsonFlag {
		if cmd.Flags().Changed("format") && format != dag.GraphFormatJSON {
			return "", fmt.Errorf("conflicting flags: --json cannot be combined with --format %s", raw)
		}
		return dag.GraphFormatJSON, nil
	}
	switch format {
	case dag.GraphFormatASCII, dag.GraphFormatMermaid, dag.GraphFormatJSON:
		return format, nil
	default:
		return "", fmt.Errorf("invalid --format %q (expected ascii, mermaid, or json)", raw)
	}
}

func resolveBlueprintAndState(cmd *cobra.Command, rootDir, stateDir, target string) (*dag.Blueprint, *dag.BlueprintRunState, error) {
	lower := strings.ToLower(target)
	hasYAMLExt := strings.HasSuffix(lower, ".yaml") || strings.HasSuffix(lower, ".yml")
	runStateExists := false
	if !hasYAMLExt {
		if runPath, pathErr := dag.RunStatePath(rootDir, stateDir, target); pathErr == nil {
			if _, statErr := os.Stat(runPath); statErr == nil {
				runStateExists = true
			} else if !os.IsNotExist(statErr) {
				return nil, nil, fmt.Errorf("stat blueprint run state %s: %w", runPath, statErr)
			}
		}
	}

	bpPath := resolveBlueprintPath(cmd, rootDir, target)
	looksLikeFile := hasYAMLExt
	if !looksLikeFile && !runStateExists {
		if info, statErr := os.Stat(bpPath); statErr == nil && !info.IsDir() {
			looksLikeFile = true
		} else if statErr != nil && !os.IsNotExist(statErr) {
			return nil, nil, fmt.Errorf("stat blueprint path %s: %w", bpPath, statErr)
		}
	}

	if looksLikeFile {
		bp, err := dag.LoadBlueprint(bpPath)
		if err != nil {
			return nil, nil, fmt.Errorf("load blueprint %s: %w", bpPath, err)
		}
		var st *dag.BlueprintRunState
		if strings.TrimSpace(bp.Name) != "" {
			runPath, pathErr := dag.RunStatePath(rootDir, stateDir, bp.Name)
			if pathErr != nil {
				return nil, nil, fmt.Errorf("resolve run state path for %q: %w", bp.Name, pathErr)
			}
			if _, statErr := os.Stat(runPath); statErr == nil {
				st, err = dag.LoadRunState(rootDir, stateDir, bp.Name)
				if err != nil {
					return nil, nil, fmt.Errorf("load run state for %q: %w", bp.Name, err)
				}
			} else if !os.IsNotExist(statErr) {
				return nil, nil, fmt.Errorf("stat blueprint run state %s: %w", runPath, statErr)
			}
		}
		return bp, st, nil
	}

	st, err := dag.LoadRunState(rootDir, stateDir, target)
	if err != nil {
		return nil, nil, fmt.Errorf("load run state for %q: %w", target, err)
	}
	var bp *dag.Blueprint
	if strings.TrimSpace(st.BlueprintPath) != "" {
		resolvedBP := st.BlueprintPath
		if !filepath.IsAbs(resolvedBP) {
			resolvedBP = filepath.Join(rootDir, filepath.FromSlash(resolvedBP))
		}
		if _, statErr := os.Stat(resolvedBP); statErr == nil {
			bp, err = dag.LoadBlueprint(resolvedBP)
			if err != nil {
				return nil, nil, fmt.Errorf("load blueprint %s: %w", resolvedBP, err)
			}
		} else if !os.IsNotExist(statErr) {
			return nil, nil, fmt.Errorf("stat blueprint %s: %w", resolvedBP, statErr)
		}
	}
	return bp, st, nil
}

func resolveBlueprintPath(cmd *cobra.Command, rootDir, bpPath string) string {
	if filepath.IsAbs(bpPath) {
		return bpPath
	}
	if cmd.Flags().Changed("dir") {
		candidate := filepath.Join(rootDir, bpPath)
		if _, statErr := os.Stat(candidate); statErr == nil || os.IsNotExist(statErr) {
			if statErr == nil {
				return candidate
			} else if _, cwdErr := os.Stat(bpPath); os.IsNotExist(cwdErr) {
				return candidate
			}
		}
	} else if _, statErr := os.Stat(bpPath); os.IsNotExist(statErr) {
		return filepath.Join(rootDir, bpPath)
	}
	return bpPath
}

func printBlueprintRunState(st *dag.BlueprintRunState) {
	fmt.Printf("Blueprint: %s (status=%s, merge_policy=%s", st.Name, st.Status, st.MergePolicy)
	if st.IntegrationBranch != "" {
		fmt.Printf(", integration_branch=%s", st.IntegrationBranch)
	}
	fmt.Println(")")
	ids := make([]string, 0, len(st.Nodes))
	for id := range st.Nodes {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		ns := st.Nodes[id]
		if ns == nil {
			continue
		}
		fmt.Printf("  - %-20s status=%-8s attempts=%d\n", ns.ID, ns.Status, ns.Attempts)
		if ns.LastError != "" {
			fmt.Printf("      error: %s\n", ns.LastError)
		}
	}
}

func init() {
	blueprintInitCmd.Flags().StringVar(&bpInitTemplate, "template", dag.TemplateParallelModules, "Built-in template name (use --list-templates to inspect)")
	blueprintInitCmd.Flags().StringVar(&bpInitLang, "lang", "auto", "Language preset (auto, go, node, python, rust, generic)")
	blueprintInitCmd.Flags().StringVar(&bpInitName, "name", "", "Blueprint name (defaults to target directory name)")
	blueprintInitCmd.Flags().BoolVar(&bpInitForce, "force", false, "Overwrite existing blueprint file")
	blueprintInitCmd.Flags().BoolVar(&bpInitListTemplates, "list-templates", false, "List available built-in blueprint templates")

	blueprintValidateCmd.Flags().BoolVar(&bpValidateJSON, "json", false, "Output validation result as JSON")

	blueprintPlanCmd.Flags().IntVar(&bpPlanMaxConcurrency, "max-concurrency", 0, "Override max concurrency when simulating waves")
	blueprintPlanCmd.Flags().BoolVar(&bpPlanJSON, "json", false, "Output execution plan as JSON")

	blueprintRunCmd.Flags().StringVar(&bpRunAgent, "agent", "", "Agent CLI to invoke (claude, gemini, codex, agy / antigravity)")
	blueprintRunCmd.Flags().IntVar(&bpRunMaxConcurrency, "max-concurrency", 0, "Override max concurrency")
	blueprintRunCmd.Flags().BoolVar(&bpRunFailFast, "fail-fast", true, "Cancel unrelated running nodes when a node fails")
	blueprintRunCmd.Flags().StringVar(&bpRunMergePolicy, "merge-policy", "", "Override merge policy (auto or manual)")
	blueprintRunCmd.Flags().StringVar(&bpRunStateDir, "state-dir", "", "Custom directory for blueprint run state (defaults to .loop/state/blueprints)")

	blueprintStatusCmd.Flags().StringVar(&bpStatusStateDir, "state-dir", "", "Custom directory for blueprint run state (defaults to .loop/state/blueprints)")
	blueprintStatusCmd.Flags().BoolVar(&bpStatusJSON, "json", false, "Output blueprint run state as JSON")

	blueprintResumeCmd.Flags().StringVar(&bpResumeAgent, "agent", "", "Agent CLI to invoke when resuming")
	blueprintResumeCmd.Flags().IntVar(&bpResumeMaxConcurrency, "max-concurrency", 0, "Override max concurrency when resuming")
	blueprintResumeCmd.Flags().StringVar(&bpResumeStateDir, "state-dir", "", "Custom directory for blueprint run state (defaults to .loop/state/blueprints)")

	blueprintCleanupCmd.Flags().BoolVar(&bpCleanupMerge, "merge", false, "Merge integration branch loop/<name> into current branch before cleanup")
	blueprintCleanupCmd.Flags().BoolVar(&bpCleanupForce, "force", false, "Force clean leftover worktrees and unmerged integration branch")
	blueprintCleanupCmd.Flags().StringVar(&bpCleanupStateDir, "state-dir", "", "Custom directory for blueprint run state (defaults to .loop/state/blueprints)")

	blueprintGraphCmd.Flags().StringVar(&bpGraphFormat, "format", dag.GraphFormatASCII, "Output format: ascii, mermaid, or json")
	blueprintGraphCmd.Flags().BoolVar(&bpGraphJSON, "json", false, "Output topology graph as JSON (shorthand for --format json)")
	blueprintGraphCmd.Flags().StringVar(&bpGraphStateDir, "state-dir", "", "Custom directory for blueprint run state (defaults to .loop/state/blueprints)")
	blueprintGraphCmd.Flags().IntVar(&bpGraphMaxConcurrency, "max-concurrency", 0, "Override max concurrency when grouping waves")
	blueprintGraphCmd.Flags().DurationVar(&bpGraphWatch, "watch", 0, "Refresh ASCII graph at the given interval until a terminal status is reached (e.g. 2s)")

	blueprintCmd.AddCommand(
		blueprintInitCmd,
		blueprintValidateCmd,
		blueprintPlanCmd,
		blueprintRunCmd,
		blueprintStatusCmd,
		blueprintResumeCmd,
		blueprintCleanupCmd,
		blueprintGraphCmd,
	)
	rootCmd.AddCommand(blueprintCmd)
}
