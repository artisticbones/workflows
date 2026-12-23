package dag

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"

	"github.com/artisticbones/workflows/internal/runlog"
	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/gate"
	"github.com/artisticbones/workflows/pkg/report"
	"github.com/artisticbones/workflows/pkg/sandbox"
	"github.com/artisticbones/workflows/pkg/state"
)

// ErrCycleDetected is returned when a Blueprint dependency graph contains a cycle (Invariant I2).
var ErrCycleDetected = errors.New("dag: cycle detected in blueprint dependencies")

// NodeRunner executes a single ready DAG node and returns its output summary or error.
type NodeRunner func(ctx context.Context, node NodeSpec) (string, error)

// AgentExecutor invokes a coding agent in a DAG node worktree.
type AgentExecutor interface {
	Execute(ctx context.Context, agentName, workDir, promptFile string) (string, error)
}

// NodeResult captures the execution outcome of a single Blueprint node.
type NodeResult struct {
	ID       string
	Output   string
	Duration time.Duration
	Err      error
}

// RunResult summarizes a completed Blueprint DAG execution.
type RunResult struct {
	Order                  []string
	Nodes                  []NodeResult
	MaxObservedConcurrency int
}

// Options configures a Blueprint DAG Scheduler.
type Options struct {
	RootDir        string
	WorktreeDir    string
	MaxConcurrency int
	FailFast       *bool
	Runner         NodeRunner
	Config         *config.Config
	AgentName      string
	AgentRunner    AgentExecutor
	Logger         log.Logger
}

// Scheduler executes Blueprint DAGs respecting topological dependencies and disjoint write sets.
type Scheduler struct {
	opts  Options
	gitMu sync.Mutex
}

// NewScheduler constructs a DAG Scheduler.
func NewScheduler(opts Options) *Scheduler {
	if opts.Logger == nil {
		opts.Logger = log.NewNopLogger()
	}
	return &Scheduler{opts: opts}
}

type nodeQueue struct {
	nodes      map[string]NodeSpec
	inDegree   map[string]int
	dependents map[string][]string
	ready      []string
}

func newNodeQueue(bp *Blueprint) (*nodeQueue, error) {
	if err := bp.Validate(); err != nil {
		return nil, err
	}
	q := &nodeQueue{
		nodes:      make(map[string]NodeSpec, len(bp.Nodes)),
		inDegree:   make(map[string]int, len(bp.Nodes)),
		dependents: make(map[string][]string, len(bp.Nodes)),
	}
	for _, n := range bp.Nodes {
		q.nodes[n.ID] = n
		seen := make(map[string]bool, len(n.DependsOn))
		for _, dep := range n.DependsOn {
			if seen[dep] {
				continue
			}
			seen[dep] = true
			q.inDegree[n.ID]++
			q.dependents[dep] = append(q.dependents[dep], n.ID)
		}
		if q.inDegree[n.ID] == 0 {
			q.ready = append(q.ready, n.ID)
		}
	}
	slices.Sort(q.ready)
	return q, nil
}

func (q *nodeQueue) complete(id string) {
	for _, dep := range q.dependents[id] {
		q.inDegree[dep]--
		if q.inDegree[dep] == 0 {
			q.ready = insertSorted(q.ready, dep)
		}
	}
}

// Validate the entire order before dispatch without consuming the scheduler's queue.
func (q nodeQueue) order() ([]string, error) {
	q.inDegree = maps.Clone(q.inDegree)
	q.ready = slices.Clone(q.ready)
	order := make([]string, 0, len(q.nodes))
	for len(q.ready) > 0 {
		id := q.ready[0]
		q.ready = q.ready[1:]
		order = append(order, id)
		q.complete(id)
	}
	if len(order) != len(q.nodes) {
		return nil, fmt.Errorf("%w: %d of %d nodes remain unscheduled", ErrCycleDetected, len(q.nodes)-len(order), len(q.nodes))
	}
	return order, nil
}

// TopoSort returns the deterministic execution order or ErrCycleDetected.
func TopoSort(bp *Blueprint) ([]NodeSpec, error) {
	q, err := newNodeQueue(bp)
	if err != nil {
		return nil, err
	}
	ids, err := q.order()
	if err != nil {
		return nil, err
	}
	nodes := make([]NodeSpec, len(ids))
	for i, id := range ids {
		nodes[i] = q.nodes[id]
	}
	return nodes, nil
}

// Run validates the Blueprint via Kahn's topological sort and concurrently executes
// ready nodes whose declared write sets are pairwise disjoint (Invariant I2).
func (s *Scheduler) Run(ctx context.Context, bp *Blueprint) (*RunResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	q, err := newNodeQueue(bp)
	if err != nil {
		return nil, err
	}
	orderIDs, err := q.order()
	if err != nil {
		return nil, err
	}

	maxConc := s.opts.MaxConcurrency
	if maxConc <= 0 {
		maxConc = bp.EffectiveMaxConcurrency()
	}
	_ = level.Info(s.opts.Logger).Log("msg", "blueprint started", "blueprint", bp.Name, "nodes", len(bp.Nodes), "max_concurrency", maxConc)

	runner := s.opts.Runner
	if runner == nil {
		for _, node := range bp.Nodes {
			if strings.TrimSpace(node.GateCmd) == "" {
				return nil, fmt.Errorf("node %q: gate_cmd is required", node.ID)
			}
		}
		sb := sandbox.NewGitManager(s.opts.RootDir)
		sb.WorktreeDir = s.opts.WorktreeDir
		if err := sb.CheckBaseBranch(ctx, bp.BaseBranch); err != nil {
			return nil, err
		}
		runner = func(ctx context.Context, node NodeSpec) (string, error) {
			return s.runInWorktree(ctx, node, bp, sb)
		}
	}

	doneCh := make(chan NodeResult, len(bp.Nodes))
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	failFast := bp.EffectiveFailFast()
	if s.opts.FailFast != nil {
		failFast = *s.opts.FailFast
	}

	running := make(map[string]NodeSpec)
	skipped := make(map[string]bool)
	results := make([]NodeResult, 0, len(bp.Nodes))
	maxObserved := 0
	var nodeErrs []error

	for {
		// Dispatch as many disjoint ready nodes as concurrency allows.
		for (!failFast || len(nodeErrs) == 0) && runCtx.Err() == nil && len(running) < maxConc {
			pickIdx := findDisjointReadyIndex(q.ready, q.nodes, running)
			if pickIdx < 0 {
				break
			}
			nodeID := q.ready[pickIdx]
			q.ready = append(q.ready[:pickIdx], q.ready[pickIdx+1:]...)
			if skipped[nodeID] {
				continue
			}
			node := q.nodes[nodeID]
			running[nodeID] = node
			if len(running) > maxObserved {
				maxObserved = len(running)
			}

			_ = level.Info(s.opts.Logger).Log(
				"msg", "dispatching dag node",
				"node", node.ID,
				"active_count", len(running),
			)

			go func(n NodeSpec) {
				start := time.Now()
				out, runErr := runner(runCtx, n)
				doneCh <- NodeResult{ID: n.ID, Output: out, Duration: time.Since(start), Err: runErr}
			}(node)
		}

		if len(running) == 0 {
			res := &RunResult{
				Order:                  orderIDs,
				Nodes:                  results,
				MaxObservedConcurrency: maxObserved,
			}
			if len(nodeErrs) > 0 {
				return res, errors.Join(nodeErrs...)
			}
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			return res, nil
		}

		result := <-doneCh
		delete(running, result.ID)
		results = append(results, result)

		if result.Err != nil {
			_ = level.Error(s.opts.Logger).Log(
				"msg", "dag node failed",
				"node", result.ID,
				"duration", result.Duration,
				"canceled", errors.Is(result.Err, context.Canceled),
				"err", result.Err.Error(),
			)
			nodeErrs = append(nodeErrs, fmt.Errorf("dag node %q failed: %w", result.ID, result.Err))
			if failFast {
				if len(nodeErrs) == 1 {
					cancel()
				}
			} else {
				for _, depID := range q.markDependentsSkipped(result.ID, skipped) {
					results = append(results, NodeResult{
						ID:  depID,
						Err: fmt.Errorf("skipped: upstream dependency %q failed", result.ID),
					})
					_ = level.Warn(s.opts.Logger).Log("msg", "skipping dag node due to failed upstream", "node", depID, "failed_upstream", result.ID)
				}
			}
			continue
		}

		_ = level.Info(s.opts.Logger).Log(
			"msg", "dag node completed",
			"node", result.ID,
			"duration", result.Duration,
		)
		q.complete(result.ID)
	}
}

func (q *nodeQueue) markDependentsSkipped(failedID string, skipped map[string]bool) []string {
	var newlySkipped []string
	queue := append([]string(nil), q.dependents[failedID]...)
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if skipped[id] {
			continue
		}
		skipped[id] = true
		newlySkipped = append(newlySkipped, id)
		queue = append(queue, q.dependents[id]...)
	}
	return newlySkipped
}

func findDisjointReadyIndex(ready []string, nodesByID map[string]NodeSpec, running map[string]NodeSpec) int {
	for i, id := range ready {
		candidate := nodesByID[id]
		conflict := false
		for _, active := range running {
			if WriteSetsOverlap(candidate.WriteSet, active.WriteSet) {
				conflict = true
				break
			}
		}
		if !conflict {
			return i
		}
	}
	return -1
}

func insertSorted(list []string, item string) []string {
	idx, _ := slices.BinarySearch(list, item)
	return slices.Insert(list, idx, item)
}

func (s *Scheduler) runInWorktree(ctx context.Context, node NodeSpec, bp *Blueprint, sb *sandbox.GitManager) (string, error) {
	if strings.TrimSpace(s.opts.RootDir) == "" {
		return "", fmt.Errorf("root dir is required for worktree execution")
	}

	taskName := "dag-" + node.ID
	logger := log.With(s.opts.Logger, "node", node.ID)
	ctx = runlog.WithLogger(ctx, logger)
	execution := &state.Execution{
		Blueprint: bp.Name, WriteSet: node.WriteSet, StartedAt: time.Now().UTC().Format(time.RFC3339Nano),
		FailurePhase: "initialization",
	}
	_ = level.Info(logger).Log("msg", "creating worktree", "branch", sandbox.BranchName(taskName))
	s.gitMu.Lock()
	wtPath, err := sb.CreateDAG(ctx, taskName)
	s.gitMu.Unlock()
	if err != nil {
		return "", fmt.Errorf("create worktree for %s: %w", node.ID, err)
	}

	_ = level.Info(logger).Log("msg", "worktree ready", "worktree", wtPath)
	gateCfg := s.nodeGateConfig(node)
	if s.opts.AgentRunner != nil {
		execution.Agent = s.opts.AgentName
		if execution.Agent == "" {
			execution.Agent = gateCfg.Agents.Default
		}
	}
	// Capture the checkout before the agent can commit or change anything.
	finalCtx := context.WithoutCancel(ctx)
	var (
		base         string
		output       string
		runErr       error
		cleanedUp    bool
		preserveTree bool
	)
	cleanupWithBackup := func(logMsg string) error {
		patchPath := filepath.Join(filepath.Dir(state.EvidencePath(wtPath, taskName)), "changes.patch")
		saved, patchErr := sb.SavePatch(finalCtx, wtPath, base, patchPath)
		if patchErr != nil {
			_ = level.Warn(logger).Log("msg", "failed to save backup patch", "err", patchErr.Error())
		} else if saved {
			_ = level.Info(logger).Log("msg", "backup patch saved", "path", patchPath)
		}
		s.gitMu.Lock()
		cleanupErr := sb.Cleanup(finalCtx, taskName, false, true)
		s.gitMu.Unlock()
		cleanedUp = true
		if cleanupErr != nil {
			_ = level.Error(logger).Log("msg", logMsg, "worktree", wtPath, "err", cleanupErr.Error())
		}
		return cleanupErr
	}
	defer func() {
		if cleanedUp || preserveTree {
			return
		}
		_ = cleanupWithBackup("deferred worktree cleanup failed")
	}()

	gateRunner := gate.NewGateRunner(wtPath, gateCfg, sb)
	gateRunner.AllowedWriteSet = node.WriteSet
	gateRunner.EmptyTestHint = "allow_empty_tests: true"
	gateRunner.DeferReport = true
	base, runErr = gateRunner.InitWorktree(finalCtx, taskName)
	if runErr == nil {
		if err := checkProtectedNewTestDeadlock(wtPath, node, gateCfg); err != nil {
			runErr = err
		}
	}
	if runErr == nil {
		execution.FailurePhase = "gate"
		if s.opts.AgentRunner != nil {
			runErr = s.runAgentGateLoop(ctx, node, wtPath, taskName, gateRunner, &output, execution)
		} else {
			runErr = runGateOnce(ctx, node, taskName, gateRunner)
		}
	}
	if runErr == nil {
		runErr = ctx.Err()
	}
	// A sibling failure cancels the worker, not persistence of its evidence.
	if err := saveExecution(finalCtx, sb, wtPath, taskName, base, execution, runErr); err != nil {
		preserveTree = true
		return output, errors.Join(runErr, fmt.Errorf("save execution evidence, worktree preserved at %s: %w", wtPath, err))
	}
	// Publish one report including attempts that ended before the first gate.
	if _, err := report.Generate(finalCtx, wtPath, taskName, gateCfg, sb); err != nil {
		preserveTree = true
		return output, errors.Join(runErr, fmt.Errorf("write DAG report, worktree preserved at %s: %w", wtPath, err))
	}
	if runErr == nil {
		runErr = ctx.Err()
	}
	if runErr != nil {
		return output, errors.Join(runErr, cleanupWithBackup("worktree cleanup failed"))
	}
	s.gitMu.Lock()
	defer s.gitMu.Unlock()
	// Never follow an archive or merge failure with a destructive cleanup.
	if err := sb.CheckBaseBranch(ctx, bp.BaseBranch); err != nil {
		preserveTree = true
		return output, err
	}
	if err := sb.Cleanup(ctx, taskName, true, false); err != nil {
		preserveTree = true
		return output, fmt.Errorf("merge and cleanup %s: %w", node.ID, err)
	}
	cleanedUp = true

	return output, nil
}

// checkProtectedNewTestDeadlock catches the unsolvable configuration where protect_new_files=true
// blocks new tests inside a node's write_set while empty test runs are also disallowed.
func checkProtectedNewTestDeadlock(wtPath string, node NodeSpec, cfg *config.Config) error {
	if cfg == nil || !cfg.Gates.ProtectNewFiles || node.AllowEmpty || node.AllowEmptyTests {
		return nil
	}
	if !isLikelyTestCommand(node.GateCmd) || len(node.WriteSet) == 0 {
		return nil
	}
	compiled := make([]*regexp.Regexp, 0, len(cfg.Gates.ProtectedRegex))
	for _, raw := range cfg.Gates.ProtectedRegex {
		if !isTestFilePattern(raw) {
			continue
		}
		re, err := regexp.Compile(raw)
		if err != nil {
			return fmt.Errorf("compile protected regex %q: %w", raw, err)
		}
		compiled = append(compiled, re)
	}
	if len(compiled) == 0 {
		return nil
	}
	hasExistingProtected := false
	for _, rawPath := range node.WriteSet {
		norm, err := normalizeWritePath(rawPath)
		if err != nil {
			continue
		}
		target := filepath.Join(wtPath, filepath.FromSlash(norm))
		info, statErr := os.Stat(target)
		if statErr != nil {
			continue
		}
		if !info.IsDir() {
			for _, re := range compiled {
				if re.MatchString(norm) {
					hasExistingProtected = true
					break
				}
			}
			continue
		}
		if err := filepath.Walk(target, func(p string, fi os.FileInfo, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if fi.IsDir() || hasExistingProtected {
				return nil
			}
			rel, relErr := filepath.Rel(wtPath, p)
			if relErr != nil {
				return relErr
			}
			relNorm := filepath.ToSlash(rel)
			for _, re := range compiled {
				if re.MatchString(relNorm) {
					hasExistingProtected = true
					return filepath.SkipAll
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("scan write_set %s for existing tests: %w", norm, err)
		}
	}
	if !hasExistingProtected {
		return fmt.Errorf("node %q config conflict: protect_new_files=true with test protected_regex blocks adding tests, while write_set has no existing test files and allow_empty_tests is false", node.ID)
	}
	return nil
}

func isTestFilePattern(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" || strings.HasSuffix(lower, `\.md$`) || strings.HasSuffix(lower, `.md$`) {
		return false
	}
	return strings.Contains(lower, "test") || strings.Contains(lower, "spec")
}

func isLikelyTestCommand(cmd string) bool {
	lower := strings.ToLower(cmd)
	for _, marker := range []string{"test", "pytest", "jest", "vitest", "mocha", "rspec", "phpunit"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func saveExecution(ctx context.Context, sb *sandbox.GitManager, dir, task, base string, execution *state.Execution, runErr error) error {
	ev, err := state.Load(dir, task)
	if err != nil {
		return err
	}
	execution.FinishedAt = time.Now().UTC().Format(time.RFC3339Nano)
	switch {
	case errors.Is(runErr, context.Canceled):
		execution.Status = state.ExecStatusCanceled
	case errors.Is(runErr, context.DeadlineExceeded):
		execution.Status = state.ExecStatusTimeout
	case runErr != nil:
		execution.Status = state.ExecStatusFailed
	default:
		execution.Status = state.ExecStatusGatePassed
		execution.FailurePhase = ""
	}
	files, err := sb.ChangedFiles(ctx, dir, base)
	if err != nil {
		return err
	}
	execution.ChangedFiles = files
	ev.Execution, ev.BaseCommit, ev.CurrentPhase = execution, base, "dag"
	if err := state.Save(dir, task, ev); err != nil {
		return err
	}
	_ = level.Info(runlog.From(ctx)).Log("msg", "node execution recorded", "status", execution.Status,
		"attempts", execution.Attempts, "rounds", ev.CurrentRound, "changed_files", len(files))
	return nil
}

func (s *Scheduler) nodeGateConfig(node NodeSpec) *config.Config {
	cfg := config.DefaultConfig()
	if s.opts.Config != nil {
		copyCfg := *s.opts.Config
		cfg = &copyCfg
	}
	// A DAG node has one explicit gate command. Required project documents are
	// handled by the normal loop entrypoint and must not block a standalone DAG.
	cfg.Gates.ProtectedRegex = cfg.Gates.EffectiveProtectedRegex()
	cfg.Gates.RequiredDocs = nil
	cfg.Gates.LintCmd = ""
	cfg.Gates.TestCmd = ""
	cfg.Gates.Stages = []config.StageConfig{{
		Name:       "dag",
		Cmd:        node.GateCmd,
		AllowEmpty: node.AllowEmpty || node.AllowEmptyTests,
	}}
	// Use the standard thresholds without the optional stage rollback rules.
	cfg.CircuitBreaker.StopOnSameError = false
	cfg.CircuitBreaker.RollbackOnRegression = false
	if cfg.CircuitBreaker.MaxRounds <= 0 {
		cfg.CircuitBreaker.MaxRounds = 5
	}
	return cfg
}

func (s *Scheduler) runAgentGateLoop(ctx context.Context, node NodeSpec, workDir, taskName string, gateRunner *gate.GateRunner, output *string, execution *state.Execution) error {
	var failure string
	for attempt := 1; ; attempt++ {
		execution.FailurePhase = "agent"
		promptPath := state.PromptPath(workDir, taskName, attempt)
		if err := os.MkdirAll(filepath.Dir(promptPath), 0o755); err != nil {
			return fmt.Errorf("create agent prompt directory for %s: %w", node.ID, err)
		}
		prompt := buildNodePrompt(node, failure, attempt)
		if err := os.WriteFile(promptPath, []byte(prompt), 0o644); err != nil {
			return fmt.Errorf("write agent prompt for %s: %w", node.ID, err)
		}
		execution.Attempts = attempt
		agentCtx, activity := runlog.WithActivity(ctx)
		probe := sandbox.AgentProgressProbe(ctx, workDir, activity)
		finish := runlog.StartWithProbe(agentCtx, "agent", probe, "agent", execution.Agent, "attempt", attempt, "timeout", gateRunner.Config.Agents.Timeout())
		agentOut, err := s.opts.AgentRunner.Execute(agentCtx, execution.Agent, workDir, promptPath)
		finish(err)
		// Retain only the last attempt's diagnostic tail, never a growing transcript.
		*output = strings.Clone(state.TailLines(agentOut, 30))
		if err != nil {
			return fmt.Errorf("agent failed for %s: %w", node.ID, err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}

		execution.FailurePhase = "gate"
		res, err := gateRunner.Verify(ctx, taskName)
		if err != nil {
			return fmt.Errorf("gate verification for %s: %w", node.ID, err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		switch res.Decision {
		case gate.DecisionPass:
			return nil
		case gate.DecisionStopCircuitBreaker:
			return fmt.Errorf("node %s circuit breaker tripped: %s", node.ID, res.BreakerState.Reason)
		case gate.DecisionRetry:
		default:
			return fmt.Errorf("node %s gate stopped with %s: %s", node.ID, res.Decision, strings.TrimSpace(res.ErrorTail))
		}

		failure = state.TailLines(res.ErrorTail, 24)
		_ = level.Info(runlog.From(ctx)).Log("msg", "retrying agent", "attempt", attempt+1, "failure_kind", res.FailureKind)
	}
}

func runGateOnce(ctx context.Context, node NodeSpec, taskName string, gateRunner *gate.GateRunner) error {
	res, err := gateRunner.Verify(ctx, taskName)
	if err != nil {
		return fmt.Errorf("gate verification for %s: %w", node.ID, err)
	}
	if res.Decision != gate.DecisionPass {
		return fmt.Errorf("node %s gate failed: %s", node.ID, strings.TrimSpace(res.ErrorTail))
	}
	return nil
}

func buildNodePrompt(node NodeSpec, failure string, attempt int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# DAG node %s\n\n", node.ID)
	fmt.Fprintf(&b, "Implement the assigned node in this worktree. This is repair attempt %d.\n\n", attempt)
	if strings.TrimSpace(node.Description) != "" {
		fmt.Fprintf(&b, "## Description\n%s\n\n", strings.TrimSpace(node.Description))
	}
	b.WriteString("## Allowed write set\n")
	if len(node.WriteSet) == 0 {
		b.WriteString("- No files are declared writable.\n")
	} else {
		for _, path := range node.WriteSet {
			fmt.Fprintf(&b, "- %s\n", path)
		}
	}
	fmt.Fprintf(&b, "\n## Gate command\n`%s`\n", strings.TrimSpace(node.GateCmd))
	b.WriteString("Only modify files in the declared write set. Run the gate command locally when useful. Do not modify tests, specifications, or gate configuration to hide failures.\n")
	if strings.TrimSpace(failure) != "" {
		fmt.Fprintf(&b, "\n## Previous gate failure\n```text\n%s\n```\nFix the failure and leave the worktree ready for another gate run.\n", failure)
	}
	return b.String()
}
