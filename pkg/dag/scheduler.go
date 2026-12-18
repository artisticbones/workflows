package dag

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/gate"
	"github.com/artisticbones/workflows/pkg/loop"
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

// TopoSort performs Kahn's topological sort over bp.Nodes and returns ErrCycleDetected
// if the dependency graph contains any cycle.
func TopoSort(bp *Blueprint) ([]NodeSpec, error) {
	if err := bp.Validate(); err != nil {
		return nil, err
	}

	nodesByID := make(map[string]NodeSpec, len(bp.Nodes))
	inDegree := make(map[string]int, len(bp.Nodes))
	dependents := make(map[string][]string, len(bp.Nodes))

	for _, n := range bp.Nodes {
		nodesByID[n.ID] = n
		inDegree[n.ID] = 0
	}

	for _, n := range bp.Nodes {
		seenDep := make(map[string]struct{}, len(n.DependsOn))
		for _, dep := range n.DependsOn {
			if _, dup := seenDep[dep]; dup {
				continue
			}
			seenDep[dep] = struct{}{}
			inDegree[n.ID]++
			dependents[dep] = append(dependents[dep], n.ID)
		}
	}

	var ready []string
	for id, deg := range inDegree {
		if deg == 0 {
			ready = append(ready, id)
		}
	}
	slices.Sort(ready)

	order := make([]NodeSpec, 0, len(bp.Nodes))
	for len(ready) > 0 {
		curr := ready[0]
		ready = ready[1:]
		order = append(order, nodesByID[curr])

		next := dependents[curr]
		slices.Sort(next)
		for _, depID := range next {
			inDegree[depID]--
			if inDegree[depID] == 0 {
				ready = insertSorted(ready, depID)
			}
		}
	}

	if len(order) != len(bp.Nodes) {
		return nil, fmt.Errorf("%w: %d of %d nodes remain unscheduled", ErrCycleDetected, len(bp.Nodes)-len(order), len(bp.Nodes))
	}
	return order, nil
}

// Run validates the Blueprint via Kahn's topological sort and concurrently executes
// ready nodes whose declared write sets are pairwise disjoint (Invariant I2).
func (s *Scheduler) Run(ctx context.Context, bp *Blueprint) (*RunResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	topoOrder, err := TopoSort(bp)
	if err != nil {
		return nil, err
	}

	maxConc := s.opts.MaxConcurrency
	if maxConc <= 0 {
		maxConc = bp.EffectiveMaxConcurrency()
	}

	runner := s.opts.Runner
	if runner == nil {
		runner = s.runInWorktree
	}

	nodesByID := make(map[string]NodeSpec, len(bp.Nodes))
	inDegree := make(map[string]int, len(bp.Nodes))
	dependents := make(map[string][]string, len(bp.Nodes))
	for _, n := range bp.Nodes {
		nodesByID[n.ID] = n
		inDegree[n.ID] = 0
	}
	for _, n := range bp.Nodes {
		seenDep := make(map[string]struct{}, len(n.DependsOn))
		for _, dep := range n.DependsOn {
			if _, dup := seenDep[dep]; dup {
				continue
			}
			seenDep[dep] = struct{}{}
			inDegree[n.ID]++
			dependents[dep] = append(dependents[dep], n.ID)
		}
	}

	var ready []string
	for id, deg := range inDegree {
		if deg == 0 {
			ready = append(ready, id)
		}
	}
	slices.Sort(ready)

	orderIDs := make([]string, len(topoOrder))
	for i, n := range topoOrder {
		orderIDs[i] = n.ID
	}

	type outcome struct {
		res NodeResult
	}
	doneCh := make(chan outcome, len(bp.Nodes))
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	running := make(map[string]NodeSpec)
	completed := make(map[string]bool, len(bp.Nodes))
	results := make([]NodeResult, 0, len(bp.Nodes))
	maxObserved := 0
	var firstErr error

	for {
		// Dispatch as many disjoint ready nodes as concurrency allows.
		for firstErr == nil && runCtx.Err() == nil && len(running) < maxConc {
			pickIdx := findDisjointReadyIndex(ready, nodesByID, running)
			if pickIdx < 0 {
				break
			}
			nodeID := ready[pickIdx]
			ready = append(ready[:pickIdx], ready[pickIdx+1:]...)
			node := nodesByID[nodeID]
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
				doneCh <- outcome{
					res: NodeResult{
						ID:       n.ID,
						Output:   out,
						Duration: time.Since(start),
						Err:      runErr,
					},
				}
			}(node)
		}

		if len(running) == 0 {
			res := &RunResult{
				Order:                  orderIDs,
				Nodes:                  results,
				MaxObservedConcurrency: maxObserved,
			}
			if firstErr != nil {
				return res, firstErr
			}
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			return res, nil
		}

		ev := <-doneCh
		delete(running, ev.res.ID)
		results = append(results, ev.res)

		if ev.res.Err != nil {
			_ = level.Error(s.opts.Logger).Log(
				"msg", "dag node failed",
				"node", ev.res.ID,
				"err", ev.res.Err,
			)
			if firstErr == nil {
				firstErr = fmt.Errorf("dag node %q failed: %w", ev.res.ID, ev.res.Err)
				cancel()
			}
			continue
		}

		_ = level.Info(s.opts.Logger).Log(
			"msg", "dag node completed",
			"node", ev.res.ID,
			"duration", ev.res.Duration,
		)
		completed[ev.res.ID] = true
		next := dependents[ev.res.ID]
		slices.Sort(next)
		for _, depID := range next {
			inDegree[depID]--
			if inDegree[depID] == 0 {
				ready = insertSorted(ready, depID)
			}
		}
	}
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

func (s *Scheduler) runInWorktree(ctx context.Context, node NodeSpec) (string, error) {
	if strings.TrimSpace(s.opts.RootDir) == "" {
		return "", fmt.Errorf("root dir is required for worktree execution")
	}
	sb := sandbox.NewGitManager(s.opts.RootDir)
	if s.opts.WorktreeDir != "" {
		sb.WorktreeDir = s.opts.WorktreeDir
	}

	taskName := "dag-" + node.ID
	s.gitMu.Lock()
	wtPath, err := sb.CreateDAG(ctx, taskName)
	s.gitMu.Unlock()
	if err != nil {
		return "", fmt.Errorf("create worktree for %s: %w", node.ID, err)
	}

	cleanupOnError := func() {
		s.gitMu.Lock()
		defer s.gitMu.Unlock()
		_ = sb.Cleanup(context.Background(), taskName, false, true)
	}

	gateCfg := s.nodeGateConfig(node)
	if err := gate.InitTaskBaselines(wtPath, taskName, gateCfg); err != nil {
		cleanupOnError()
		return "", fmt.Errorf("initialize gate baselines for %s: %w", node.ID, err)
	}

	gateRunner := gate.NewGateRunner(wtPath, gateCfg, sb)
	breaker := loop.NewCircuitBreaker(loop.DefaultSameErrorLimit, loop.DefaultTamperLimit)
	var output strings.Builder
	if s.opts.AgentRunner != nil {
		if err := s.runAgentGateLoop(ctx, node, wtPath, taskName, gateRunner, breaker, &output); err != nil {
			cleanupOnError()
			return output.String(), err
		}
	} else if err := s.runGateOnce(ctx, node, wtPath, taskName, gateRunner, breaker); err != nil {
		cleanupOnError()
		return output.String(), err
	}

	s.gitMu.Lock()
	mergeErr := sb.Cleanup(ctx, taskName, true, false)
	s.gitMu.Unlock()
	if mergeErr != nil {
		cleanupOnError()
		return output.String(), fmt.Errorf("merge and cleanup %s: %w", node.ID, mergeErr)
	}

	return output.String(), nil
}

func (s *Scheduler) nodeGateConfig(node NodeSpec) *config.Config {
	cfg := config.DefaultConfig()
	if s.opts.Config != nil {
		copyCfg := *s.opts.Config
		copyCfg.Gates = s.opts.Config.Gates
		copyCfg.CircuitBreaker = s.opts.Config.CircuitBreaker
		cfg = &copyCfg
	}
	// A DAG node has one explicit gate command. Required project documents are
	// handled by the normal loop entrypoint and must not block a standalone DAG.
	cfg.Gates.RequiredDocs = nil
	cfg.Gates.LintCmd = ""
	cfg.Gates.TestCmd = ""
	cfg.Gates.Stages = []config.StageConfig{{
		Name:       "dag",
		Cmd:        node.GateCmd,
		AllowEmpty: node.AllowEmpty || node.AllowEmptyTests,
	}}
	// The DAG-level breaker owns repeated gate failures. Keep GateRunner's
	// patch-loop detectors from stopping before the three-fingerprint threshold.
	cfg.CircuitBreaker.StopOnSameError = false
	cfg.CircuitBreaker.RollbackOnRegression = false
	if cfg.CircuitBreaker.MaxRounds <= 0 {
		cfg.CircuitBreaker.MaxRounds = 5
	}
	return cfg
}

func (s *Scheduler) runAgentGateLoop(ctx context.Context, node NodeSpec, workDir, taskName string, gateRunner *gate.GateRunner, breaker *loop.CircuitBreaker, output *strings.Builder) error {
	var failure string
	for attempt := 1; ; attempt++ {
		promptPath := state.PromptPath(workDir, taskName, attempt)
		if err := os.MkdirAll(filepath.Dir(promptPath), 0o755); err != nil {
			return fmt.Errorf("create agent prompt directory for %s: %w", node.ID, err)
		}
		prompt := buildNodePrompt(node, failure, attempt)
		if err := os.WriteFile(promptPath, []byte(prompt), 0o644); err != nil {
			return fmt.Errorf("write agent prompt for %s: %w", node.ID, err)
		}
		agentOut, err := s.opts.AgentRunner.Execute(ctx, s.opts.AgentName, workDir, promptPath)
		if strings.TrimSpace(agentOut) != "" {
			fmt.Fprintf(output, "[agent %s attempt %d]\n%s\n", node.ID, attempt, strings.TrimSpace(agentOut))
		}
		if err != nil {
			return fmt.Errorf("agent failed for %s: %w", node.ID, err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}

		res, err := gateRunner.Verify(ctx, taskName)
		if err != nil {
			return fmt.Errorf("gate verification for %s: %w", node.ID, err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.recordNodeBreaker(workDir, taskName, breaker.Record(res.ErrorTail, len(res.ViolatedFiles) > 0, res.Passed)); err != nil {
			return err
		}
		if res.Passed {
			return nil
		}
		if breaker.Tripped() {
			return fmt.Errorf("node %s circuit breaker tripped: %s", node.ID, breaker.State().Reason)
		}
		if res.Decision == gate.DecisionStopMaxRounds || res.Decision == gate.DecisionStopCircuitBreaker {
			return fmt.Errorf("node %s gate stopped with %s: %s", node.ID, res.Decision, strings.TrimSpace(res.ErrorTail))
		}

		failure = state.TailLines(res.ErrorTail, 24)
	}
}

func (s *Scheduler) runGateOnce(ctx context.Context, node NodeSpec, workDir, taskName string, gateRunner *gate.GateRunner, breaker *loop.CircuitBreaker) error {
	res, err := gateRunner.Verify(ctx, taskName)
	if err != nil {
		return fmt.Errorf("gate verification for %s: %w", node.ID, err)
	}
	if err := s.recordNodeBreaker(workDir, taskName, breaker.Record(res.ErrorTail, len(res.ViolatedFiles) > 0, res.Passed)); err != nil {
		return err
	}
	if res.Passed {
		return nil
	}
	if breaker.Tripped() {
		return fmt.Errorf("node %s circuit breaker tripped: %s", node.ID, breaker.State().Reason)
	}
	return fmt.Errorf("node %s gate failed: %s", node.ID, strings.TrimSpace(res.ErrorTail))
}

func (s *Scheduler) recordNodeBreaker(workDir, taskName string, breakerState state.BreakerState) error {
	ev, err := state.Load(workDir, taskName)
	if err != nil {
		return fmt.Errorf("load DAG state for %s: %w", taskName, err)
	}
	ev.BreakerState = &breakerState
	ev.CurrentPhase = "dag"
	if err := state.Save(workDir, taskName, ev); err != nil {
		return fmt.Errorf("save DAG breaker state for %s: %w", taskName, err)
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
