package dag

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-kit/log/level"

	"github.com/artisticbones/workflows/internal/runlog"
	"github.com/artisticbones/workflows/pkg/adapter"
	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/gate"
	"github.com/artisticbones/workflows/pkg/sandbox"
	"github.com/artisticbones/workflows/pkg/state"
)

const resumeNoticeHeader = "## Resume Notice\nPrevious agent execution was interrupted before finishing. Inspect existing changes in this worktree and continue completing the fix.\n\n"

// ErrAgentPaused indicates an agent invocation failed or timed out and preserved the worktree
// with pending_resume state for a subsequent resume run.
var ErrAgentPaused = errors.New("agent execution paused")

// PlanWave represents one concurrent dispatch wave in a blueprint execution plan.
type PlanWave struct {
	Wave  int      `json:"wave"`
	Nodes []string `json:"nodes"`
}

// SerialConflict documents two nodes without an explicit dependency edge that must
// run sequentially because their declared write sets overlap.
type SerialConflict struct {
	NodeA string `json:"node_a"`
	NodeB string `json:"node_b"`
}

// PlanResult summarizes the static execution plan of a Blueprint DAG without modifying Git state.
type PlanResult struct {
	Name            string           `json:"name"`
	MergePolicy     string           `json:"merge_policy"`
	MaxConcurrency  int              `json:"max_concurrency"`
	Order           []string         `json:"order"`
	Waves           []PlanWave       `json:"waves"`
	SerialConflicts []SerialConflict `json:"serial_conflicts,omitempty"`
	Warnings        []string         `json:"warnings,omitempty"`
}

// PreflightWarnings reports non-fatal required_docs and protect_new_files deadlock checks
// against rootDir without creating worktrees or invoking agents.
func PreflightWarnings(rootDir string, bp *Blueprint, cfg *config.Config) []string {
	if bp == nil {
		return nil
	}
	var warnings []string
	if len(bp.RequiredDocs) > 0 {
		if err := (config.GatesConfig{RequiredDocs: bp.RequiredDocs}).ValidateRequiredDocs(rootDir); err != nil {
			warnings = append(warnings, err.Error())
		}
	}
	if cfg != nil && cfg.Gates.ProtectNewFiles {
		for _, node := range bp.Nodes {
			if err := CheckProtectedNewTestDeadlock(rootDir, node, cfg); err != nil {
				warnings = append(warnings, err.Error())
			}
		}
	}
	return warnings
}

// Plan validates bp, runs Kahn's cycle check, and simulates wave-by-wave concurrent dispatch.
func Plan(bp *Blueprint, maxConcurrency int) (*PlanResult, error) {
	q, err := newNodeQueue(bp)
	if err != nil {
		return nil, err
	}
	orderIDs, err := q.order()
	if err != nil {
		return nil, err
	}
	maxConc := maxConcurrency
	if maxConc <= 0 {
		maxConc = bp.EffectiveMaxConcurrency()
	}

	var waves []PlanWave
	waveNum := 1
	for len(q.ready) > 0 {
		var batch []string
		active := make(map[string]NodeSpec)
		for len(batch) < maxConc {
			pickIdx := findDisjointReadyIndex(q.ready, q.nodes, active)
			if pickIdx < 0 {
				break
			}
			id := q.ready[pickIdx]
			q.ready = append(q.ready[:pickIdx], q.ready[pickIdx+1:]...)
			active[id] = q.nodes[id]
			batch = append(batch, id)
		}
		if len(batch) == 0 {
			break
		}
		slices.Sort(batch)
		waves = append(waves, PlanWave{Wave: waveNum, Nodes: batch})
		waveNum++
		for _, id := range batch {
			q.complete(id)
		}
	}

	conflicts := findUnorderedWriteConflicts(bp)
	return &PlanResult{
		Name:            bp.Name,
		MergePolicy:     bp.EffectiveMergePolicy(),
		MaxConcurrency:  maxConc,
		Order:           orderIDs,
		Waves:           waves,
		SerialConflicts: conflicts,
	}, nil
}

func findUnorderedWriteConflicts(bp *Blueprint) []SerialConflict {
	if bp == nil {
		return nil
	}
	reachable := computeReachability(bp)
	var conflicts []SerialConflict
	for i := 0; i < len(bp.Nodes); i++ {
		for j := i + 1; j < len(bp.Nodes); j++ {
			a, b := bp.Nodes[i], bp.Nodes[j]
			if reachable[a.ID][b.ID] || reachable[b.ID][a.ID] {
				continue
			}
			if WriteSetsOverlap(a.WriteSet, b.WriteSet) {
				nodeA, nodeB := a.ID, b.ID
				if nodeA > nodeB {
					nodeA, nodeB = nodeB, nodeA
				}
				conflicts = append(conflicts, SerialConflict{NodeA: nodeA, NodeB: nodeB})
			}
		}
	}
	return conflicts
}

func computeReachability(bp *Blueprint) map[string]map[string]bool {
	deps := make(map[string][]string, len(bp.Nodes))
	for _, n := range bp.Nodes {
		deps[n.ID] = n.DependsOn
	}
	reach := make(map[string]map[string]bool, len(bp.Nodes))
	var visit func(id string) map[string]bool
	visit = func(id string) map[string]bool {
		if r, ok := reach[id]; ok {
			return r
		}
		r := make(map[string]bool)
		for _, d := range deps[id] {
			r[d] = true
			for anc := range visit(d) {
				r[anc] = true
			}
		}
		reach[id] = r
		return r
	}
	for _, n := range bp.Nodes {
		visit(n.ID)
	}
	return reach
}

type agentMetaExecutor interface {
	ExecuteWithMeta(ctx context.Context, agentName, workDir, promptFile string) (string, adapter.ExecMeta, error)
}

type nodeTelemetry struct {
	execution *state.Execution
	startedAt time.Time
	lastMeta  *adapter.ExecMeta
}

func (t *nodeTelemetry) recordAgent(meta adapter.ExecMeta) {
	cp := meta
	t.lastMeta = &cp
	if t.execution.AgentModel == "" && meta.Model != "" {
		t.execution.AgentModel = meta.Model
	}
	t.execution.TotalPromptBytes += meta.PromptBytes
	t.execution.TotalStdoutBytes += meta.StdoutBytes
	t.execution.TotalStderrBytes += meta.StderrBytes
}

func (t *nodeTelemetry) stampLastRoundOrWarn(ctx context.Context, workDir, taskName string) {
	if err := t.stampLastRound(workDir, taskName); err != nil {
		_ = level.Warn(runlog.From(ctx)).Log("msg", "failed to attach agent telemetry to round record", "err", err.Error())
	}
}

func (t *nodeTelemetry) stampLastRound(workDir, taskName string) error {
	if t == nil || t.lastMeta == nil {
		return nil
	}
	meta := t.lastMeta
	t.lastMeta = nil

	ev, err := state.Load(workDir, taskName)
	if err != nil {
		return err
	}
	if len(ev.History) == 0 {
		return nil
	}
	idx := len(ev.History) - 1
	ev.History[idx].AgentDurationMS = meta.Duration.Milliseconds()
	ev.History[idx].AgentExitCode = meta.ExitCode
	ev.History[idx].PromptBytes = meta.PromptBytes
	ev.History[idx].StdoutBytes = meta.StdoutBytes
	ev.History[idx].StderrBytes = meta.StderrBytes
	return state.Save(workDir, taskName, ev)
}

func (s *Scheduler) resumeInterruptedAgent(ctx context.Context, node NodeSpec, workDir, taskName string, gateRunner *gate.GateRunner, output *string, telemetry *nodeTelemetry, preserveOnAgentErr bool) (bool, error) {
	execution := telemetry.execution
	ev, err := state.Load(workDir, taskName)
	if err != nil {
		return false, fmt.Errorf("load state for resume check: %w", err)
	}
	if ev.PendingResume == nil {
		return false, nil
	}
	if s.opts.AgentRunner == nil {
		return false, fmt.Errorf("task %s has pending_resume state but no agent runner is configured", taskName)
	}

	pending := *ev.PendingResume
	pending.Agent = resolveAgentName(s.opts.AgentName, pending.Agent)
	if pending.Agent == "" {
		pending.Agent = gateRunner.Config.Agents.Default
	}
	if _, statErr := os.Stat(pending.PromptFile); statErr != nil {
		return true, fmt.Errorf("resume prompt file %s missing (worktree %s): %w", pending.PromptFile, workDir, statErr)
	}
	rawPrompt, err := os.ReadFile(pending.PromptFile)
	if err != nil {
		return true, fmt.Errorf("read resume prompt file %s: %w", pending.PromptFile, err)
	}
	if !strings.HasPrefix(string(rawPrompt), resumeNoticeHeader) {
		if err := WriteFileAtomic(pending.PromptFile, []byte(resumeNoticeHeader+string(rawPrompt)), 0o644); err != nil {
			return true, fmt.Errorf("update resume prompt file %s: %w", pending.PromptFile, err)
		}
	}

	_ = level.Info(runlog.From(ctx)).Log(
		"msg", "resuming interrupted agent round",
		"task", taskName,
		"agent", pending.Agent,
		"stage", pending.Stage,
		"round", pending.Round,
		"worktree", workDir,
	)

	execution.Agent = pending.Agent
	execution.Attempts++
	execution.FailurePhase = "agent"
	if err := s.executeAgentOrPause(ctx, node, workDir, taskName, gateRunner, pending, output, telemetry, preserveOnAgentErr); err != nil {
		return true, err
	}

	freshEv, err := state.Load(workDir, taskName)
	if err != nil {
		return true, fmt.Errorf("reload state to clear pending resume: %w", err)
	}
	freshEv.PendingResume = nil
	if err := state.Save(workDir, taskName, freshEv); err != nil {
		return true, fmt.Errorf("clear pending resume state: %w", err)
	}
	return true, nil
}

func (s *Scheduler) executeAgentOrPause(ctx context.Context, node NodeSpec, workDir, taskName string, gateRunner *gate.GateRunner, run state.ResumeState, output *string, telemetry *nodeTelemetry, preserveOnAgentErr bool) error {
	agentCtx, activity := runlog.WithActivity(ctx)
	probe := sandbox.AgentProgressProbe(ctx, workDir, activity)
	finish := runlog.StartWithProbe(agentCtx, "agent", probe,
		"task", taskName, "agent", run.Agent, "stage", run.Stage, "round", run.Round,
		"timeout", gateRunner.Config.Agents.Timeout())
	var (
		agentOut string
		meta     adapter.ExecMeta
		err      error
	)
	if metaExec, ok := s.opts.AgentRunner.(agentMetaExecutor); ok {
		agentOut, meta, err = metaExec.ExecuteWithMeta(agentCtx, run.Agent, workDir, run.PromptFile)
	} else {
		start := time.Now()
		var promptBytes int64
		if info, statErr := os.Stat(run.PromptFile); statErr != nil {
			_ = level.Warn(runlog.From(ctx)).Log("msg", "failed to stat prompt file for telemetry", "prompt", run.PromptFile, "err", statErr.Error())
		} else {
			promptBytes = info.Size()
		}
		agentOut, err = s.opts.AgentRunner.Execute(agentCtx, run.Agent, workDir, run.PromptFile)
		meta = adapter.ExecMeta{
			Agent:       run.Agent,
			Duration:    time.Since(start),
			PromptBytes: promptBytes,
			StdoutBytes: int64(len(agentOut)),
		}
	}
	finish(err)
	if telemetry != nil {
		telemetry.recordAgent(meta)
	}
	// Retain only the last attempt's diagnostic tail, never a growing transcript.
	*output = strings.Clone(state.TailLines(agentOut, 30))
	if err == nil {
		return nil
	}

	if preserveOnAgentErr {
		ev, loadErr := state.Load(workDir, taskName)
		if loadErr != nil {
			return fmt.Errorf("agent %q failed (%w) and failed to load state: %w", run.Agent, err, loadErr)
		}
		run.Reason = err.Error()
		ev.PendingResume = &run
		if saveErr := state.Save(workDir, taskName, ev); saveErr != nil {
			return fmt.Errorf("agent %q failed (%w) and failed to save resume state: %w", run.Agent, err, saveErr)
		}
		kind := "failed"
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			kind = "timed out"
		case errors.Is(err, context.Canceled):
			kind = "canceled"
		}
		_ = level.Warn(runlog.From(ctx)).Log(
			"msg", "pausing node after agent error; worktree preserved",
			"task", taskName,
			"agent", run.Agent,
			"stage", run.Stage,
			"round", run.Round,
			"worktree", workDir,
			"reason", kind,
		)
		bpName := ""
		if telemetry != nil && telemetry.execution != nil {
			bpName = telemetry.execution.Blueprint
		}
		hint := resumeHint(s.opts.SingleTask, bpName, taskName)
		return fmt.Errorf("%w: paused: agent %q %s at stage %q round %d (worktree preserved at %s); %s: %w",
			ErrAgentPaused, run.Agent, kind, run.Stage, run.Round, workDir, hint, err)
	}
	return fmt.Errorf("agent failed for %s: %w", node.ID, err)
}

func resumeHint(singleTask bool, bpName, taskName string) string {
	if singleTask {
		return fmt.Sprintf("re-run `looper run %s` to resume", taskName)
	}
	if trimmed := strings.TrimSpace(bpName); trimmed != "" {
		return fmt.Sprintf("run `looper blueprint resume %s` to resume", trimmed)
	}
	return "run `looper blueprint resume <name>` to resume"
}

func (s *Scheduler) runVerifyFirstLoop(ctx context.Context, node NodeSpec, workDir, taskName string, gateRunner *gate.GateRunner, output *string, telemetry *nodeTelemetry, preserveOnAgentErr bool) error {
	execution := telemetry.execution
	for {
		execution.FailurePhase = "gate"
		res, err := gateRunner.Verify(ctx, taskName)
		if err != nil {
			return err
		}
		telemetry.stampLastRoundOrWarn(ctx, workDir, taskName)
		if err := ctx.Err(); err != nil {
			return err
		}

		switch res.Decision {
		case gate.DecisionPass:
			return nil
		case gate.DecisionStagePassed, gate.DecisionStageRolledBack:
			continue
		case gate.DecisionStopCircuitBreaker, gate.DecisionStopMaxRounds:
			return fmt.Errorf("stopped at stage %s with %s (%s), see report %s",
				res.Stage, res.Decision, res.ActionableAdvice, res.ReportFile)
		}

		promptFile := state.PromptPath(workDir, taskName, res.TaskRound)
		if err := os.MkdirAll(filepath.Dir(promptFile), 0o755); err != nil {
			return fmt.Errorf("mkdir prompt dir: %w", err)
		}
		promptContent, err := buildStageFixPrompt(workDir, node, gateRunner.Config, res, !s.opts.SingleTask)
		if err != nil {
			return err
		}
		if err := WriteFileAtomic(promptFile, []byte(promptContent), 0o644); err != nil {
			return fmt.Errorf("write prompt file: %w", err)
		}

		if s.opts.AgentRunner == nil {
			return fmt.Errorf("verification failed at stage %s round %d with %s and no agent runner configured", res.Stage, res.Round, res.Decision)
		}
		agentName := resolveAgentName(s.opts.AgentName, gateRunner.Config.Agents.Default)
		execution.Agent = agentName
		execution.Attempts++
		execution.FailurePhase = "agent"
		if err := s.executeAgentOrPause(ctx, node, workDir, taskName, gateRunner, state.ResumeState{
			Agent:      agentName,
			Stage:      res.Stage,
			Round:      res.Round,
			PromptFile: promptFile,
		}, output, telemetry, preserveOnAgentErr); err != nil {
			return err
		}
	}
}

func buildStageFixPrompt(workDir string, node NodeSpec, cfg *config.Config, res *gate.VerifyResult, includeWriteSet bool) (string, error) {
	instructions, err := config.BuildSessionInstructions(workDir, "")
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Fix Stage %s Errors (Round %d)\n\n", res.Stage, res.Round)
	b.WriteString(instructions)
	if cfg != nil {
		b.WriteString(cfg.Gates.FormatRequiredDocsSection())
	}
	if includeWriteSet {
		writeNodeConstraints(&b, node)
	}
	fmt.Fprintf(&b, "\n\n%s\n\n## Error Tail\n```text\n%s\n```\n", res.ActionableAdvice, res.ErrorTail)
	return b.String(), nil
}

func buildNodePromptWithContext(workDir string, node NodeSpec, cfg *config.Config, failure string, attempt int) (string, error) {
	instructions, err := config.BuildSessionInstructions(workDir, "")
	if err != nil {
		return "", fmt.Errorf("build session instructions for node %s: %w", node.ID, err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# DAG node %s\n\n", node.ID)
	fmt.Fprintf(&b, "Implement the assigned node in this worktree. This is repair attempt %d.\n\n", attempt)
	if strings.TrimSpace(instructions) != "" {
		b.WriteString(instructions)
		b.WriteString("\n\n")
	}
	if cfg != nil {
		if docs := cfg.Gates.FormatRequiredDocsSection(); strings.TrimSpace(docs) != "" {
			b.WriteString(strings.TrimLeft(docs, "\n"))
			b.WriteString("\n\n")
		}
	}
	if strings.TrimSpace(node.Description) != "" {
		fmt.Fprintf(&b, "## Description\n%s\n\n", strings.TrimSpace(node.Description))
	}
	writeNodeConstraints(&b, node)
	if strings.TrimSpace(failure) != "" {
		fmt.Fprintf(&b, "\n## Previous gate failure\n```text\n%s\n```\nFix the failure and leave the worktree ready for another gate run.\n", failure)
	}
	return b.String(), nil
}

func writeNodeConstraints(b *strings.Builder, node NodeSpec) {
	b.WriteString("## Allowed write set\n")
	if len(node.WriteSet) == 0 {
		b.WriteString("- No files are declared writable.\n")
	} else {
		for _, p := range node.WriteSet {
			fmt.Fprintf(b, "- %s\n", p)
		}
	}
	stages := node.EffectiveStages()
	if len(stages) == 1 {
		fmt.Fprintf(b, "\n## Gate command\n`%s`\n", strings.TrimSpace(stages[0].Cmd))
	} else if len(stages) > 1 {
		b.WriteString("\n## Verification stages\n")
		for _, sc := range stages {
			fmt.Fprintf(b, "- %s: `%s`\n", sc.Name, strings.TrimSpace(sc.Cmd))
		}
	}
	b.WriteString("Only modify files in the declared write set. Run the gate command locally when useful. Do not modify tests, specifications, or gate configuration to hide failures.\n")
}

func resolveAgentName(preferred, fallback string) string {
	if strings.TrimSpace(preferred) != "" {
		return preferred
	}
	return fallback
}
