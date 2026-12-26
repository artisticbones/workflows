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
	MergePolicy    string
	SingleTask     bool
	Resume         bool
	BlueprintPath  string
	StateDir       string
	Runner         NodeRunner
	Config         *config.Config
	AgentName      string
	AgentRunner    AgentExecutor
	Logger         log.Logger
}

// Scheduler executes Blueprint DAGs respecting topological dependencies and disjoint write sets.
type Scheduler struct {
	opts              Options
	gitMu             sync.Mutex
	stateMu           sync.Mutex
	runState          *BlueprintRunState
	mergePolicy       string
	integrationBranch string
	ruleSnapshotHash  string
	ruleHashes        map[string]string
	runStartedAt      time.Time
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
	mergePolicy := bp.EffectiveMergePolicy()
	if mp := strings.ToLower(strings.TrimSpace(s.opts.MergePolicy)); mp != "" {
		if mp != MergePolicyAuto && mp != MergePolicyManual {
			return nil, fmt.Errorf("invalid merge_policy %q: expected %q or %q", s.opts.MergePolicy, MergePolicyAuto, MergePolicyManual)
		}
		mergePolicy = mp
	}
	s.mergePolicy = mergePolicy
	s.integrationBranch = ""
	s.runState = nil
	s.ruleSnapshotHash = ""
	s.ruleHashes = nil
	s.runStartedAt = time.Now()
	if strings.TrimSpace(s.opts.RootDir) != "" {
		if snapHash, hashes, snapErr := config.ComputeRuleSnapshot(s.opts.RootDir); snapErr != nil {
			_ = level.Warn(s.opts.Logger).Log("msg", "failed to compute rule snapshot hash", "err", snapErr.Error())
		} else {
			s.ruleSnapshotHash = snapHash
			s.ruleHashes = hashes
		}
	}

	_ = level.Info(s.opts.Logger).Log("msg", "blueprint started", "blueprint", bp.Name, "nodes", len(bp.Nodes), "max_concurrency", maxConc, "merge_policy", mergePolicy)

	passedAlready := make(map[string]bool)
	runner := s.opts.Runner
	if runner == nil {
		if err := bp.ValidateRunnable(); err != nil {
			return nil, err
		}
		if len(bp.RequiredDocs) > 0 {
			if err := (config.GatesConfig{RequiredDocs: bp.RequiredDocs}).ValidateRequiredDocs(s.opts.RootDir); err != nil {
				return nil, err
			}
		}
		sb := sandbox.NewGitManager(s.opts.RootDir)
		sb.WorktreeDir = s.opts.WorktreeDir
		if err := sb.CheckBaseBranch(ctx, bp.BaseBranch); err != nil {
			return nil, err
		}
		if mergePolicy == MergePolicyManual && !s.opts.SingleTask {
			if strings.TrimSpace(bp.Name) == "" {
				return nil, fmt.Errorf("blueprint name is required when merge_policy is %q", MergePolicyManual)
			}
			s.integrationBranch = sandbox.BranchName(bp.Name)
			if err := sb.EnsureBranch(ctx, s.integrationBranch, "HEAD"); err != nil {
				return nil, err
			}
		}
		if strings.TrimSpace(bp.Name) != "" || strings.TrimSpace(s.opts.StateDir) != "" {
			if err := s.initRunState(bp, mergePolicy, maxConc, passedAlready); err != nil {
				return nil, err
			}
		}
		runner = func(ctx context.Context, node NodeSpec) (string, error) {
			return s.runInWorktree(ctx, node, bp, sb)
		}
	}

	if len(passedAlready) > 0 {
		q.skipCompleted(passedAlready)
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
	for _, id := range orderIDs {
		if passedAlready[id] {
			results = append(results, NodeResult{ID: id, Output: "skipped (already passed)"})
		}
	}
	maxObserved := 0
	var nodeErrs []error
	hasPaused := false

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
			s.updateNodeState(nodeID, func(ns *NodeRunState) {
				ns.Status = NodeStatusRunning
				ns.LastError = ""
			})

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
			finalStatus := BlueprintStatusPassed
			if len(nodeErrs) > 0 {
				if hasPaused {
					finalStatus = BlueprintStatusPaused
				} else {
					finalStatus = BlueprintStatusFailed
				}
			} else if ctx.Err() != nil {
				finalStatus = BlueprintStatusPaused
			}
			s.setBlueprintStatus(finalStatus)
			postRunErr := s.runPostRunHook(ctx, bp, finalStatus)
			if len(nodeErrs) > 0 {
				if postRunErr != nil {
					nodeErrs = append(nodeErrs, postRunErr)
				}
				return res, errors.Join(nodeErrs...)
			}
			if ctx.Err() != nil {
				if postRunErr != nil {
					return res, errors.Join(ctx.Err(), postRunErr)
				}
				return res, ctx.Err()
			}
			if postRunErr != nil {
				return res, postRunErr
			}
			return res, nil
		}

		result := <-doneCh
		delete(running, result.ID)
		results = append(results, result)

		if result.Err != nil {
			paused := errors.Is(result.Err, ErrAgentPaused)
			if paused {
				hasPaused = true
			}
			s.updateNodeState(result.ID, func(ns *NodeRunState) {
				if paused {
					ns.Status = NodeStatusPaused
				} else {
					ns.Status = NodeStatusFailed
				}
				ns.LastError = state.TailLines(result.Err.Error(), 10)
			})
			_ = level.Error(s.opts.Logger).Log(
				"msg", "dag node failed",
				"node", result.ID,
				"duration", result.Duration,
				"canceled", errors.Is(result.Err, context.Canceled),
				"paused", paused,
				"err", result.Err.Error(),
			)
			nodeErrs = append(nodeErrs, fmt.Errorf("dag node %q failed: %w", result.ID, result.Err))
			if failFast {
				if len(nodeErrs) == 1 {
					cancel()
				}
			} else {
				for _, depID := range q.markDependentsSkipped(result.ID, skipped) {
					s.updateNodeState(depID, func(ns *NodeRunState) {
						ns.Status = NodeStatusSkipped
						ns.LastError = fmt.Sprintf("upstream dependency %q failed", result.ID)
					})
					results = append(results, NodeResult{
						ID:  depID,
						Err: fmt.Errorf("skipped: upstream dependency %q failed", result.ID),
					})
					_ = level.Warn(s.opts.Logger).Log("msg", "skipping dag node due to failed upstream", "node", depID, "failed_upstream", result.ID)
				}
			}
			continue
		}

		s.updateNodeState(result.ID, func(ns *NodeRunState) {
			ns.Status = NodeStatusPassed
			ns.LastError = ""
		})
		_ = level.Info(s.opts.Logger).Log(
			"msg", "dag node completed",
			"node", result.ID,
			"duration", result.Duration,
		)
		q.complete(result.ID)
	}
}

func (q *nodeQueue) skipCompleted(passed map[string]bool) {
	q.ready = nil
	for id := range q.inDegree {
		q.inDegree[id] = 0
	}
	for _, n := range q.nodes {
		if passed[n.ID] {
			continue
		}
		seen := make(map[string]bool, len(n.DependsOn))
		for _, dep := range n.DependsOn {
			if seen[dep] || passed[dep] {
				continue
			}
			seen[dep] = true
			q.inDegree[n.ID]++
		}
		if q.inDegree[n.ID] == 0 {
			q.ready = append(q.ready, n.ID)
		}
	}
	slices.Sort(q.ready)
}

func taskNameForNode(nodeID string, singleTask bool) string {
	if singleTask {
		return nodeID
	}
	return "dag-" + nodeID
}

func resolveBackupPatchLogPath(rootDir, taskName, fallback string, cleanupSucceeded bool) (string, error) {
	if !cleanupSucceeded {
		return fallback, nil
	}
	arch, err := state.LatestArchive(rootDir, taskName)
	if err != nil {
		return fallback, err
	}
	if arch == "" {
		return fallback, nil
	}
	archivedPatch := filepath.Join(arch, "changes.patch")
	if _, statErr := os.Stat(archivedPatch); statErr != nil {
		if os.IsNotExist(statErr) {
			return fallback, nil
		}
		return fallback, statErr
	}
	return archivedPatch, nil
}

func (s *Scheduler) recordNodeArchive(nodeID, taskName string) {
	if arch, archErr := state.LatestArchive(s.opts.RootDir, taskName); archErr == nil && arch != "" {
		s.updateNodeState(nodeID, func(ns *NodeRunState) {
			ns.ArchivedDir = arch
		})
	} else if archErr != nil {
		_ = level.Warn(s.opts.Logger).Log("msg", "failed to locate latest node archive", "node", nodeID, "task", taskName, "err", archErr.Error())
	}
}

func (s *Scheduler) initRunState(bp *Blueprint, mergePolicy string, maxConc int, passedAlready map[string]bool) error {
	if _, err := RunStatePath(s.opts.RootDir, s.opts.StateDir, bp.Name); err != nil {
		return err
	}
	var st *BlueprintRunState
	if s.opts.Resume {
		loaded, err := LoadRunState(s.opts.RootDir, s.opts.StateDir, bp.Name)
		if err != nil {
			return err
		}
		if loaded.Status == BlueprintStatusMerged || loaded.Status == BlueprintStatusCleaned {
			return fmt.Errorf("cannot resume blueprint %q in terminal status %q", bp.Name, loaded.Status)
		}
		st = loaded
		for id, ns := range st.Nodes {
			if ns != nil && ns.Status == NodeStatusPassed {
				passedAlready[id] = true
			}
		}
	} else {
		failFast := bp.EffectiveFailFast()
		if s.opts.FailFast != nil {
			failFast = *s.opts.FailFast
		}
		st = &BlueprintRunState{
			SchemaVersion:     "1",
			Name:              bp.Name,
			BlueprintPath:     s.opts.BlueprintPath,
			BaseBranch:        bp.BaseBranch,
			IntegrationBranch: s.integrationBranch,
			MergePolicy:       mergePolicy,
			MaxConcurrency:    maxConc,
			FailFast:          &failFast,
			SingleTask:        s.opts.SingleTask,
			RuleSnapshotHash:  s.ruleSnapshotHash,
			RuleHashes:        maps.Clone(s.ruleHashes),
			Nodes:             make(map[string]*NodeRunState, len(bp.Nodes)),
		}
	}
	if st.SchemaVersion == "" {
		st.SchemaVersion = "1"
	}
	if s.ruleSnapshotHash != "" {
		st.RuleSnapshotHash = s.ruleSnapshotHash
		st.RuleHashes = maps.Clone(s.ruleHashes)
	}
	st.Status = BlueprintStatusRunning
	st.MergePolicy = mergePolicy
	st.MaxConcurrency = maxConc
	if s.integrationBranch != "" {
		st.IntegrationBranch = s.integrationBranch
	}
	for _, n := range bp.Nodes {
		if _, ok := st.Nodes[n.ID]; !ok {
			taskName := taskNameForNode(n.ID, s.opts.SingleTask)
			st.Nodes[n.ID] = &NodeRunState{
				ID:       n.ID,
				TaskName: taskName,
				Branch:   sandbox.BranchName(taskName),
				Status:   NodeStatusPending,
			}
		}
	}
	s.runState = st
	return SaveRunState(s.opts.RootDir, s.opts.StateDir, st)
}

func (s *Scheduler) updateNodeState(nodeID string, fn func(*NodeRunState)) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.runState == nil {
		return
	}
	ns, ok := s.runState.Nodes[nodeID]
	if !ok {
		ns = &NodeRunState{ID: nodeID}
		s.runState.Nodes[nodeID] = ns
	}
	fn(ns)
	ns.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if err := SaveRunState(s.opts.RootDir, s.opts.StateDir, s.runState); err != nil {
		_ = level.Warn(s.opts.Logger).Log("msg", "failed to persist blueprint node state", "blueprint", s.runState.Name, "node", nodeID, "err", err.Error())
	}
}

func (s *Scheduler) setBlueprintStatus(status string) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.runState == nil {
		return
	}
	s.runState.Status = status
	if !s.runStartedAt.IsZero() {
		s.runState.TotalDurationMS = time.Since(s.runStartedAt).Milliseconds()
	}
	if err := SaveRunState(s.opts.RootDir, s.opts.StateDir, s.runState); err != nil {
		_ = level.Warn(s.opts.Logger).Log("msg", "failed to persist blueprint status", "blueprint", s.runState.Name, "status", status, "err", err.Error())
	}
}

func (s *Scheduler) setPostRunResult(res *PostRunResult) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.runState == nil {
		return
	}
	s.runState.PostRun = res
	if err := SaveRunState(s.opts.RootDir, s.opts.StateDir, s.runState); err != nil {
		_ = level.Warn(s.opts.Logger).Log("msg", "failed to persist post_run result", "blueprint", s.runState.Name, "err", err.Error())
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

	taskName := taskNameForNode(node.ID, s.opts.SingleTask)
	logger := log.With(s.opts.Logger, "node", node.ID)
	ctx = runlog.WithLogger(ctx, logger)
	nodeStart := time.Now()
	execution := &state.Execution{
		Blueprint:        bp.Name,
		WriteSet:         node.WriteSet,
		StartedAt:        nodeStart.UTC().Format(time.RFC3339Nano),
		FailurePhase:     "initialization",
		RuleSnapshotHash: s.ruleSnapshotHash,
		RuleHashes:       maps.Clone(s.ruleHashes),
	}
	telemetry := &nodeTelemetry{execution: execution, startedAt: nodeStart}

	var (
		wtPath string
		reused bool
		err    error
	)
	if s.opts.SingleTask || s.opts.Resume {
		wtPath, err = sb.FindWorktree(ctx, taskName)
		if err != nil {
			return "", fmt.Errorf("find worktree for %s: %w", node.ID, err)
		}
		reused = wtPath != ""
	}
	if !reused {
		if s.opts.SingleTask {
			wtPath, err = gate.StartTask(ctx, s.opts.RootDir, taskName)
			if err != nil {
				return "", err
			}
		} else {
			_ = level.Info(logger).Log("msg", "creating worktree", "branch", sandbox.BranchName(taskName))
			startRef := "HEAD"
			if s.mergePolicy == MergePolicyManual && s.integrationBranch != "" {
				startRef = s.integrationBranch
			}
			s.gitMu.Lock()
			wtPath, err = sb.CreateDAGFrom(ctx, taskName, startRef)
			s.gitMu.Unlock()
			if err != nil {
				if !s.opts.Resume {
					// Best-effort probe so callers paused earlier get the right resume command without masking CreateDAGFrom's error.
					if existingWT, findErr := sb.FindWorktree(ctx, taskName); findErr == nil && existingWT != "" {
						if ev, loadErr := state.Load(existingWT, taskName); loadErr == nil && ev.PendingResume != nil {
							return "", fmt.Errorf("create worktree for %s: %w (pending_resume found; %s)", node.ID, err, resumeHint(false, bp.Name, taskName))
						}
					}
				}
				return "", fmt.Errorf("create worktree for %s: %w", node.ID, err)
			}
			if len(bp.RequiredDocs) > 0 {
				synced, syncErr := gate.SyncRequiredDocs(s.opts.RootDir, wtPath, bp.RequiredDocs)
				if syncErr != nil {
					s.gitMu.Lock()
					cleanupErr := sb.Cleanup(context.WithoutCancel(ctx), taskName, false, true)
					s.gitMu.Unlock()
					return "", errors.Join(syncErr, cleanupErr)
				}
				if synced {
					if cpErr := sb.Checkpoint(ctx, wtPath, "loop: sync required docs"); cpErr != nil {
						s.gitMu.Lock()
						cleanupErr := sb.Cleanup(context.WithoutCancel(ctx), taskName, false, true)
						s.gitMu.Unlock()
						return "", errors.Join(fmt.Errorf("checkpoint synced required docs: %w", cpErr), cleanupErr)
					}
				}
			}
		}
	}

	_ = level.Info(logger).Log("msg", "worktree ready", "task", taskName, "worktree", wtPath, "reused", reused)
	s.updateNodeState(node.ID, func(ns *NodeRunState) {
		ns.TaskName = taskName
		ns.Branch = sandbox.BranchName(taskName)
		ns.Worktree = wtPath
	})

	gateCfg := s.nodeGateConfig(node, bp)
	if s.opts.AgentRunner != nil {
		execution.Agent = s.opts.AgentName
		if execution.Agent == "" {
			execution.Agent = gateCfg.Agents.Default
		}
	}
	preserveOnAgentErr := s.opts.SingleTask || s.mergePolicy == MergePolicyManual
	// Capture the checkout before the agent can commit or change anything.
	finalCtx := context.WithoutCancel(ctx)
	var (
		base         string
		output       string
		runErr       error
		cleanedUp    bool
		preserveTree = s.opts.SingleTask
	)
	cleanupWithBackup := func(logMsg string) error {
		patchPath := filepath.Join(filepath.Dir(state.EvidencePath(wtPath, taskName)), "changes.patch")
		saved, patchErr := sb.SavePatch(finalCtx, wtPath, base, patchPath)
		if patchErr != nil {
			_ = level.Warn(logger).Log("msg", "failed to save backup patch", "err", patchErr.Error())
		}
		s.gitMu.Lock()
		cleanupErr := sb.Cleanup(finalCtx, taskName, false, true)
		s.gitMu.Unlock()
		cleanedUp = true
		if saved {
			logPath, archErr := resolveBackupPatchLogPath(s.opts.RootDir, taskName, patchPath, cleanupErr == nil)
			if archErr != nil {
				_ = level.Warn(logger).Log("msg", "failed to locate archived backup patch", "task", taskName, "err", archErr.Error())
			}
			_ = level.Info(logger).Log("msg", "backup patch saved", "path", logPath)
		}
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
	if !s.opts.SingleTask {
		gateRunner.AllowedWriteSet = node.WriteSet
		gateRunner.EmptyTestHint = "allow_empty_tests: true"
		gateRunner.DeferReport = true
	}
	if reused {
		ev, loadErr := state.Load(wtPath, taskName)
		if loadErr != nil {
			runErr = loadErr
		} else {
			base = ev.BaseCommit
			if base == "" {
				base, runErr = sb.HeadCommit(finalCtx, wtPath)
			}
		}
	} else if s.opts.SingleTask {
		// gate.StartTask already initialized baselines and evidence.json.
		base, runErr = sb.HeadCommit(finalCtx, wtPath)
	} else {
		base, runErr = gateRunner.InitWorktree(finalCtx, taskName)
	}
	if runErr == nil && !s.opts.SingleTask {
		if err := checkProtectedNewTestDeadlock(wtPath, node, gateCfg); err != nil {
			runErr = err
		}
	}
	if runErr == nil {
		resumed, resumeErr := s.resumeInterruptedAgent(ctx, node, wtPath, taskName, gateRunner, &output, telemetry, preserveOnAgentErr)
		if resumeErr != nil {
			runErr = resumeErr
		} else if node.VerifyFirst {
			runErr = s.runVerifyFirstLoop(ctx, node, wtPath, taskName, gateRunner, &output, telemetry, preserveOnAgentErr)
		} else if s.opts.AgentRunner != nil {
			runErr = s.runAgentGateLoop(ctx, node, wtPath, taskName, gateRunner, &output, telemetry, resumed, preserveOnAgentErr)
		} else {
			execution.FailurePhase = "gate"
			runErr = runGateOnce(ctx, node, taskName, gateRunner)
		}
	}
	if runErr == nil {
		runErr = ctx.Err()
	}
	s.updateNodeState(node.ID, func(ns *NodeRunState) {
		ns.Attempts += execution.Attempts
	})

	if errors.Is(runErr, ErrAgentPaused) {
		preserveTree = true
		if err := saveExecution(finalCtx, sb, wtPath, taskName, base, telemetry, runErr, s.opts.SingleTask); err != nil {
			_ = level.Warn(logger).Log("msg", "failed to save paused execution telemetry", "err", err.Error())
		}
		return output, runErr
	}
	if s.opts.SingleTask {
		// Preserve single-task worktrees on both PASS (awaiting cleanup --merge) and STOP_* (for inspection).
		preserveTree = true
		if err := saveExecution(finalCtx, sb, wtPath, taskName, base, telemetry, runErr, true); err != nil {
			_ = level.Warn(logger).Log("msg", "failed to save single-task execution telemetry", "err", err.Error())
		}
		return output, runErr
	}

	// A sibling failure cancels the worker, not persistence of its evidence.
	if err := saveExecution(finalCtx, sb, wtPath, taskName, base, telemetry, runErr, false); err != nil {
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
	if s.mergePolicy == MergePolicyManual && s.integrationBranch != "" {
		ev, loadErr := state.Load(wtPath, taskName)
		if loadErr != nil {
			preserveTree = true
			return output, fmt.Errorf("load verified commit for %s: %w", node.ID, loadErr)
		}
		commit := ev.VerifiedCommit
		if commit == "" {
			commit, loadErr = sb.HeadCommit(ctx, wtPath)
			if loadErr != nil {
				preserveTree = true
				return output, loadErr
			}
		}
		if err := sb.MergeCommitIntoBranch(ctx, s.integrationBranch, commit, "Merge "+sandbox.BranchName(taskName)); err != nil {
			preserveTree = true
			return output, fmt.Errorf("merge %s into %s: %w", node.ID, s.integrationBranch, err)
		}
		if err := sb.CleanupAfterMerge(finalCtx, taskName, s.integrationBranch); err != nil {
			preserveTree = true
			_ = level.Warn(logger).Log("msg", "post-merge worktree cleanup failed; node remains passed and merged", "node", node.ID, "task", taskName, "worktree", wtPath, "err", err.Error())
		} else {
			cleanedUp = true
		}
		s.recordNodeArchive(node.ID, taskName)
		return output, nil
	}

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
	s.recordNodeArchive(node.ID, taskName)

	return output, nil
}

// CheckProtectedNewTestDeadlock catches the unsolvable configuration where protect_new_files=true
// blocks new tests inside a node's write_set while empty test runs are also disallowed.
func CheckProtectedNewTestDeadlock(wtPath string, node NodeSpec, cfg *config.Config) error {
	return checkProtectedNewTestDeadlock(wtPath, node, cfg)
}

func checkProtectedNewTestDeadlock(wtPath string, node NodeSpec, cfg *config.Config) error {
	if cfg == nil || !cfg.Gates.ProtectNewFiles || node.AllowEmpty || node.AllowEmptyTests {
		return nil
	}
	hasTestStage := false
	for _, sc := range node.EffectiveStages() {
		if !sc.AllowEmpty && isLikelyTestCommand(sc.Cmd) {
			hasTestStage = true
			break
		}
	}
	if !hasTestStage || len(node.WriteSet) == 0 {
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

func saveExecution(ctx context.Context, sb *sandbox.GitManager, dir, task, base string, telemetry *nodeTelemetry, runErr error, singleTask bool) error {
	ev, err := state.Load(dir, task)
	if err != nil {
		return err
	}
	execution := telemetry.execution
	execution.FinishedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if !telemetry.startedAt.IsZero() {
		execution.DurationMS = time.Since(telemetry.startedAt).Milliseconds()
	}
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
	ev.Execution = execution
	if ev.BaseCommit == "" {
		ev.BaseCommit = base
	}
	if !singleTask {
		ev.CurrentPhase = "dag"
	}
	if err := state.Save(dir, task, ev); err != nil {
		return err
	}
	_ = level.Info(runlog.From(ctx)).Log("msg", "node execution recorded", "status", execution.Status,
		"attempts", execution.Attempts, "rounds", ev.CurrentRound, "changed_files", len(files),
		"duration_ms", execution.DurationMS)
	return nil
}

func (s *Scheduler) nodeGateConfig(node NodeSpec, bp *Blueprint) *config.Config {
	cfg := config.DefaultConfig()
	if s.opts.Config != nil {
		copyCfg := *s.opts.Config
		cfg = &copyCfg
	}
	// Preserve protected regexes derived from the project's config required_docs
	// even when the blueprint itself does not enforce their existence.
	protected := cfg.Gates.EffectiveProtectedRegex()
	if bp != nil {
		cfg.Gates.RequiredDocs = append([]string(nil), bp.RequiredDocs...)
		cfg.Gates.LintCmd = bp.LintCmd
	} else {
		cfg.Gates.RequiredDocs = nil
		cfg.Gates.LintCmd = ""
	}
	cfg.Gates.ProtectedRegex = protected
	cfg.Gates.ProtectedRegex = cfg.Gates.EffectiveProtectedRegex()
	cfg.Gates.TestCmd = ""
	cfg.Gates.Stages = node.EffectiveStages()
	// Use node-level rollback overrides when specified; explicit DAG nodes default to false.
	if node.StopOnSameError != nil {
		cfg.CircuitBreaker.StopOnSameError = *node.StopOnSameError
	} else {
		cfg.CircuitBreaker.StopOnSameError = false
	}
	if node.RollbackOnRegression != nil {
		cfg.CircuitBreaker.RollbackOnRegression = *node.RollbackOnRegression
	} else {
		cfg.CircuitBreaker.RollbackOnRegression = false
	}
	if cfg.CircuitBreaker.MaxRounds <= 0 {
		cfg.CircuitBreaker.MaxRounds = 5
	}
	return cfg
}

func (s *Scheduler) runAgentGateLoop(ctx context.Context, node NodeSpec, workDir, taskName string, gateRunner *gate.GateRunner, output *string, telemetry *nodeTelemetry, verifyBeforeNextAgent bool, preserveOnAgentErr bool) error {
	execution := telemetry.execution
	var failure string
	activeStage := currentStageName(node)
	for attempt := 1; ; attempt++ {
		if !verifyBeforeNextAgent {
			execution.FailurePhase = "agent"
			promptPath := state.PromptPath(workDir, taskName, attempt)
			if err := os.MkdirAll(filepath.Dir(promptPath), 0o755); err != nil {
				return fmt.Errorf("create agent prompt directory for %s: %w", node.ID, err)
			}
			prompt, err := buildNodePromptWithContext(workDir, node, gateRunner.Config, failure, attempt)
			if err != nil {
				return err
			}
			if err := WriteFileAtomic(promptPath, []byte(prompt), 0o644); err != nil {
				return fmt.Errorf("write agent prompt for %s: %w", node.ID, err)
			}
			execution.Attempts = attempt
			agentName := resolveAgentName(execution.Agent, gateRunner.Config.Agents.Default)
			execution.Agent = agentName
			if err := s.executeAgentOrPause(ctx, node, workDir, taskName, gateRunner, state.ResumeState{
				Agent:      agentName,
				Stage:      activeStage,
				Round:      attempt,
				PromptFile: promptPath,
			}, output, telemetry, preserveOnAgentErr); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		verifyBeforeNextAgent = false

		// Advance through consecutive passing/rolled-back stages before asking the agent again.
		for {
			execution.FailurePhase = "gate"
			res, err := gateRunner.Verify(ctx, taskName)
			if err != nil {
				return fmt.Errorf("gate verification for %s: %w", node.ID, err)
			}
			telemetry.stampLastRoundOrWarn(ctx, workDir, taskName)
			if err := ctx.Err(); err != nil {
				return err
			}
			switch res.Decision {
			case gate.DecisionPass:
				return nil
			case gate.DecisionStagePassed, gate.DecisionStageRolledBack:
				if res.NextStage != "" {
					activeStage = res.NextStage
				}
				continue
			case gate.DecisionStopCircuitBreaker:
				return fmt.Errorf("node %s circuit breaker tripped: %s", node.ID, res.BreakerState.Reason)
			case gate.DecisionRetry:
				activeStage = res.Stage
				failure = state.TailLines(res.ErrorTail, 24)
				_ = level.Info(runlog.From(ctx)).Log("msg", "retrying agent", "attempt", attempt+1, "stage", res.Stage, "failure_kind", res.FailureKind)
			default:
				return fmt.Errorf("node %s gate stopped with %s: %s", node.ID, res.Decision, strings.TrimSpace(res.ErrorTail))
			}
			break
		}
	}
}

func currentStageName(node NodeSpec) string {
	if stages := node.EffectiveStages(); len(stages) > 0 {
		return stages[0].Name
	}
	return "dag"
}

func runGateOnce(ctx context.Context, node NodeSpec, taskName string, gateRunner *gate.GateRunner) error {
	for {
		res, err := gateRunner.Verify(ctx, taskName)
		if err != nil {
			return fmt.Errorf("gate verification for %s: %w", node.ID, err)
		}
		switch res.Decision {
		case gate.DecisionPass:
			return nil
		case gate.DecisionStagePassed, gate.DecisionStageRolledBack:
			continue
		default:
			return fmt.Errorf("node %s gate failed: %s", node.ID, strings.TrimSpace(res.ErrorTail))
		}
	}
}
