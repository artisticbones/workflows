// Package dag parses BLUEPRINT.yaml graphs and schedules disjoint-write-set nodes concurrently.
package dag

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/sandbox"
)

const (
	defaultMaxConcurrency = 4

	// MergePolicyAuto merges passing DAG nodes directly into the current branch and cleans up.
	MergePolicyAuto = "auto"
	// MergePolicyManual retains task/integration branches for explicit human review and merge.
	MergePolicyManual = "manual"
)

// Blueprint defines a DAG of tasks with dependencies, declared write sets, and gate commands.
type Blueprint struct {
	Version        string                `yaml:"version"`
	Name           string                `yaml:"name"`
	BaseBranch     string                `yaml:"base_branch,omitempty"`
	MaxConcurrency int                   `yaml:"max_concurrency,omitempty"`
	FailFast       *bool                 `yaml:"fail_fast,omitempty"`
	MergePolicy    string                `yaml:"merge_policy,omitempty"`
	RequiredDocs   []string              `yaml:"required_docs,omitempty"`
	LintCmd        string                `yaml:"lint_cmd,omitempty"`
	PostRun        *config.PostRunConfig `yaml:"post_run,omitempty"`
	Nodes          []NodeSpec            `yaml:"nodes"`
}

// EffectiveFailFast returns whether a node failure cancels unrelated running nodes (default true).
func (b *Blueprint) EffectiveFailFast() bool {
	if b != nil && b.FailFast != nil {
		return *b.FailFast
	}
	return true
}

// EffectiveMergePolicy returns MergePolicy when explicitly set, otherwise MergePolicyAuto
// to keep explicit BLUEPRINT.yaml files backward compatible.
func (b *Blueprint) EffectiveMergePolicy() string {
	if b == nil {
		return MergePolicyAuto
	}
	switch strings.ToLower(strings.TrimSpace(b.MergePolicy)) {
	case MergePolicyManual:
		return MergePolicyManual
	default:
		return MergePolicyAuto
	}
}

// NodeSpec describes one vertex in a Blueprint DAG.
type NodeSpec struct {
	ID          string               `yaml:"id"`
	Description string               `yaml:"description,omitempty"`
	DependsOn   []string             `yaml:"depends_on,omitempty"`
	WriteSet    []string             `yaml:"write_set,omitempty"`
	GateCmd     string               `yaml:"gate_cmd,omitempty"`
	Stages      []config.StageConfig `yaml:"stages,omitempty"`
	// AllowEmpty is a legacy alias for AllowEmptyTests; it does not control empty git diffs.
	AllowEmpty           bool  `yaml:"allow_empty,omitempty"`
	AllowEmptyTests      bool  `yaml:"allow_empty_tests,omitempty"`
	StopOnSameError      *bool `yaml:"stop_on_same_error,omitempty"`
	RollbackOnRegression *bool `yaml:"rollback_on_regression,omitempty"`
	VerifyFirst          bool  `yaml:"verify_first,omitempty"`
}

// EffectiveStages returns the node's ordered verification stages, normalizing a single GateCmd
// into a "dag" stage when Stages is omitted.
func (n NodeSpec) EffectiveStages() []config.StageConfig {
	if len(n.Stages) > 0 {
		out := make([]config.StageConfig, len(n.Stages))
		copy(out, n.Stages)
		return out
	}
	if strings.TrimSpace(n.GateCmd) != "" {
		return []config.StageConfig{{
			Name:       "dag",
			Cmd:        n.GateCmd,
			AllowEmpty: n.AllowEmpty || n.AllowEmptyTests,
		}}
	}
	return nil
}

// FromTaskConfig synthesizes an implicit single-node Blueprint representing a traditional
// single-task closed loop with manual merge, verify-first execution, and full stage semantics.
func FromTaskConfig(taskName string, cfg *config.Config) (*Blueprint, error) {
	if err := sandbox.ValidateTaskName(taskName); err != nil {
		return nil, fmt.Errorf("invalid task name %q: %w", taskName, err)
	}
	if cfg == nil {
		return nil, fmt.Errorf("config is required")
	}
	stages, err := cfg.Gates.ValidatedStages()
	if err != nil {
		return nil, err
	}
	stopOnSame := cfg.CircuitBreaker.StopOnSameError
	rollbackReg := cfg.CircuitBreaker.RollbackOnRegression
	bp := &Blueprint{
		Version:      "1",
		Name:         taskName,
		MergePolicy:  MergePolicyManual,
		RequiredDocs: append([]string(nil), cfg.Gates.RequiredDocs...),
		LintCmd:      cfg.Gates.LintCmd,
		PostRun:      clonePostRun(cfg.PostRun),
		Nodes: []NodeSpec{{
			ID:                   taskName,
			Stages:               stages,
			StopOnSameError:      &stopOnSame,
			RollbackOnRegression: &rollbackReg,
			VerifyFirst:          true,
		}},
	}
	if err := bp.ValidateRunnable(); err != nil {
		return nil, err
	}
	return bp, nil
}

// LoadBlueprint reads, parses, and validates a BLUEPRINT.yaml file from disk.
func LoadBlueprint(filePath string) (*Blueprint, error) {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("read blueprint %s: %w", filePath, err)
	}
	return ParseBlueprint(raw)
}

// ParseBlueprint decodes YAML bytes into a validated Blueprint.
func ParseBlueprint(raw []byte) (*Blueprint, error) {
	var bp Blueprint
	if err := yaml.Unmarshal(raw, &bp); err != nil {
		return nil, fmt.Errorf("parse blueprint yaml: %w", err)
	}
	if err := bp.Validate(); err != nil {
		return nil, err
	}
	return &bp, nil
}

// EffectiveMaxConcurrency returns MaxConcurrency when positive, otherwise the default concurrency limit.
func (b *Blueprint) EffectiveMaxConcurrency() int {
	if b != nil && b.MaxConcurrency > 0 {
		return b.MaxConcurrency
	}
	return defaultMaxConcurrency
}

// Validate checks node ID uniqueness, task-name safety, dependency references, merge_policy,
// stage/gate declarations, required_docs entries, and write-set path sanity.
// Cycles are checked separately by TopoSort so callers can match ErrCycleDetected explicitly.
func (b *Blueprint) Validate() error {
	if b == nil {
		return fmt.Errorf("blueprint is nil")
	}
	if mp := strings.ToLower(strings.TrimSpace(b.MergePolicy)); mp != "" && mp != MergePolicyAuto && mp != MergePolicyManual {
		return fmt.Errorf("invalid merge_policy %q: expected %q or %q", b.MergePolicy, MergePolicyAuto, MergePolicyManual)
	}
	if b.PostRun != nil {
		if b.PostRun.TimeoutSec < 0 {
			return fmt.Errorf("post_run.timeout_sec must be >= 0")
		}
		if b.PostRun.MinScore < 0 || b.PostRun.MinScore > 100 {
			return fmt.Errorf("post_run.min_score must be between 0 and 100")
		}
	}
	for i, doc := range b.RequiredDocs {
		trimmed := strings.TrimSpace(doc)
		if trimmed == "" {
			return fmt.Errorf("required_docs[%d]: path must not be empty", i)
		}
		if !filepath.IsAbs(trimmed) {
			if _, err := normalizeWritePath(trimmed); err != nil {
				return fmt.Errorf("required_docs[%d] %q: %w", i, doc, err)
			}
		}
	}
	if len(b.Nodes) == 0 {
		return fmt.Errorf("blueprint must define at least one node")
	}

	seen := make(map[string]struct{}, len(b.Nodes))
	for i, n := range b.Nodes {
		id := strings.TrimSpace(n.ID)
		if id == "" {
			return fmt.Errorf("node[%d]: id is required", i)
		}
		if id != n.ID {
			return fmt.Errorf("node[%d]: id %q must not have leading or trailing whitespace", i, n.ID)
		}
		if strings.Contains(id, "/") {
			return fmt.Errorf("node %q: id must not contain '/'", id)
		}
		if err := sandbox.ValidateTaskName(id); err != nil {
			return fmt.Errorf("node %q: %w", id, err)
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("duplicate node id %q", id)
		}
		seen[id] = struct{}{}

		if len(n.Stages) > 0 && strings.TrimSpace(n.GateCmd) != "" {
			return fmt.Errorf("node %q: specify either gate_cmd or stages, not both", id)
		}
		if len(n.Stages) > 0 {
			stageNames := make(map[string]bool, len(n.Stages))
			for j, sc := range n.Stages {
				name := strings.TrimSpace(sc.Name)
				cmd := strings.TrimSpace(sc.Cmd)
				if name == "" || cmd == "" || stageNames[name] {
					return fmt.Errorf("node %q stages[%d] (%q): unique name and non-empty cmd required", id, j, sc.Name)
				}
				stageNames[name] = true
			}
		}

		for _, wp := range n.WriteSet {
			if _, err := normalizeWritePath(wp); err != nil {
				return fmt.Errorf("node %q write_set entry %q: %w", id, wp, err)
			}
		}
	}

	for _, n := range b.Nodes {
		for _, dep := range n.DependsOn {
			if _, ok := seen[dep]; !ok {
				return fmt.Errorf("node %q depends_on unknown node %q", n.ID, dep)
			}
		}
	}
	return nil
}

// ValidateRunnable performs Validate plus checks required for real worktree execution:
// every node must declare either gate_cmd or stages, and manual multi-node blueprints
// require a valid blueprint name for their integration branch.
func (b *Blueprint) ValidateRunnable() error {
	if err := b.Validate(); err != nil {
		return err
	}
	for _, n := range b.Nodes {
		if len(n.EffectiveStages()) == 0 {
			return fmt.Errorf("node %q: gate_cmd or stages is required", n.ID)
		}
	}
	if b.EffectiveMergePolicy() == MergePolicyManual {
		if strings.TrimSpace(b.Name) == "" {
			return fmt.Errorf("blueprint name is required when merge_policy is %q", MergePolicyManual)
		}
		if err := sandbox.ValidateTaskName(b.Name); err != nil {
			return fmt.Errorf("blueprint name %q: %w", b.Name, err)
		}
	}
	return nil
}

// WriteSetsOverlap reports whether two declared write sets intersect, including
// exact matches and directory-prefix containment (Invariant I2).
func WriteSetsOverlap(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	normA := make([]string, 0, len(a))
	for _, p := range a {
		n, err := normalizeWritePath(p)
		if err != nil {
			// Treat invalid paths conservatively as conflicting.
			return true
		}
		normA = append(normA, n)
	}
	for _, p := range b {
		nb, err := normalizeWritePath(p)
		if err != nil {
			return true
		}
		for _, na := range normA {
			if pathsOverlap(na, nb) {
				return true
			}
		}
	}
	return false
}

func normalizeWritePath(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("path must not be empty")
	}
	s = strings.ReplaceAll(s, "\\", "/")
	s = filepath.ToSlash(s)
	cleaned := path.Clean(s)
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "" {
		cleaned = "."
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("path escapes repository root")
	}
	return cleaned, nil
}

func clonePostRun(p *config.PostRunConfig) *config.PostRunConfig {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

func pathsOverlap(a, b string) bool {
	if a == "." || b == "." {
		return true
	}
	if a == b {
		return true
	}
	return strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}
