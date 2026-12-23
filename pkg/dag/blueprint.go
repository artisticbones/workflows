// Package dag parses BLUEPRINT.yaml graphs and schedules disjoint-write-set nodes concurrently.
package dag

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/artisticbones/workflows/pkg/sandbox"
)

const defaultMaxConcurrency = 4

// Blueprint defines a DAG of tasks with dependencies, declared write sets, and gate commands.
type Blueprint struct {
	Version        string     `yaml:"version"`
	Name           string     `yaml:"name"`
	BaseBranch     string     `yaml:"base_branch,omitempty"`
	MaxConcurrency int        `yaml:"max_concurrency,omitempty"`
	FailFast       *bool      `yaml:"fail_fast,omitempty"`
	Nodes          []NodeSpec `yaml:"nodes"`
}

// EffectiveFailFast returns whether a node failure cancels unrelated running nodes (default true).
func (b *Blueprint) EffectiveFailFast() bool {
	if b != nil && b.FailFast != nil {
		return *b.FailFast
	}
	return true
}

// NodeSpec describes one vertex in a Blueprint DAG.
type NodeSpec struct {
	ID          string   `yaml:"id"`
	Description string   `yaml:"description,omitempty"`
	DependsOn   []string `yaml:"depends_on,omitempty"`
	WriteSet    []string `yaml:"write_set,omitempty"`
	GateCmd     string   `yaml:"gate_cmd"`
	// AllowEmpty is a legacy alias for AllowEmptyTests; it does not control empty git diffs.
	AllowEmpty      bool `yaml:"allow_empty,omitempty"`
	AllowEmptyTests bool `yaml:"allow_empty_tests,omitempty"`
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

// Validate checks node ID uniqueness, task-name safety, dependency references, and write-set path sanity.
// Cycles are checked separately by TopoSort so callers can match ErrCycleDetected explicitly.
func (b *Blueprint) Validate() error {
	if b == nil {
		return fmt.Errorf("blueprint is nil")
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

func pathsOverlap(a, b string) bool {
	if a == "." || b == "." {
		return true
	}
	if a == b {
		return true
	}
	return strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}
