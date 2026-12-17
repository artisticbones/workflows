package dag

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"

	"github.com/artisticbones/workflows/pkg/sandbox"
)

// ErrCycleDetected is returned when a Blueprint dependency graph contains a cycle (Invariant I2).
var ErrCycleDetected = errors.New("dag: cycle detected in blueprint dependencies")

// NodeRunner executes a single ready DAG node and returns its output summary or error.
type NodeRunner func(ctx context.Context, node NodeSpec) (string, error)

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
	wtPath, err := sb.Create(ctx, taskName)
	s.gitMu.Unlock()
	if err != nil {
		return "", fmt.Errorf("create worktree for %s: %w", node.ID, err)
	}

	cleanupOnError := func() {
		s.gitMu.Lock()
		defer s.gitMu.Unlock()
		_ = sb.Cleanup(context.Background(), taskName, false, true)
	}

	var output string
	if strings.TrimSpace(node.GateCmd) != "" {
		out, cmdErr := runShellCommand(ctx, wtPath, node.GateCmd)
		output = out
		if cmdErr != nil {
			cleanupOnError()
			return output, fmt.Errorf("gate_cmd failed: %w (%s)", cmdErr, strings.TrimSpace(out))
		}
	}

	if err := sb.Checkpoint(ctx, wtPath, fmt.Sprintf("dag: complete %s", node.ID)); err != nil {
		cleanupOnError()
		return output, fmt.Errorf("checkpoint %s: %w", node.ID, err)
	}

	s.gitMu.Lock()
	mergeErr := sb.Cleanup(ctx, taskName, true, false)
	s.gitMu.Unlock()
	if mergeErr != nil {
		cleanupOnError()
		return output, fmt.Errorf("merge and cleanup %s: %w", node.ID, mergeErr)
	}

	return output, nil
}

func runShellCommand(ctx context.Context, dir, cmdStr string) (string, error) {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd", "/C", cmdStr)
	} else {
		cmd = exec.CommandContext(ctx, "sh", "-c", cmdStr)
	}
	cmd.Dir = dir
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}
