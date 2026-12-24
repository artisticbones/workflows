package dag

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/sandbox"
	"github.com/artisticbones/workflows/pkg/state"
)

// BlueprintStatus constants describe the persisted lifecycle state of a blueprint run.
const (
	BlueprintStatusRunning = "running"
	BlueprintStatusPassed  = "passed"
	BlueprintStatusPaused  = "paused"
	BlueprintStatusFailed  = "failed"
	BlueprintStatusMerged  = "merged"
	BlueprintStatusCleaned = "cleaned"
)

// NodeStatus constants describe the persisted lifecycle state of a single node within a blueprint run.
const (
	NodeStatusPending = "pending"
	NodeStatusRunning = "running"
	NodeStatusPassed  = "passed"
	NodeStatusPaused  = "paused"
	NodeStatusFailed  = "failed"
	NodeStatusSkipped = "skipped"
)

// NodeRunState captures one node's persisted execution state inside a blueprint run.
type NodeRunState struct {
	ID          string `json:"id"`
	TaskName    string `json:"task_name"`
	Branch      string `json:"branch,omitempty"`
	Worktree    string `json:"worktree,omitempty"`
	Status      string `json:"status"`
	Attempts    int    `json:"attempts,omitempty"`
	LastError   string `json:"last_error,omitempty"`
	ArchivedDir string `json:"archived_dir,omitempty"`
	UpdatedAt   string `json:"updated_at"`
}

// PostRunResult captures the outcome of the optional terminal post_run hook.
type PostRunResult struct {
	Cmd        string   `json:"cmd"`
	ExitCode   int      `json:"exit_code"`
	DurationMS int64    `json:"duration_ms"`
	RawScore   *float64 `json:"raw_score,omitempty"`
	FinalScore *float64 `json:"final_score,omitempty"`
	Passed     bool     `json:"passed"`
	Error      string   `json:"error,omitempty"`
}

// BlueprintRunState persists blueprint-level progress so status, resume, and cleanup
// operate across invocations.
type BlueprintRunState struct {
	SchemaVersion     string                   `json:"schema_version,omitempty"`
	Name              string                   `json:"name"`
	BlueprintPath     string                   `json:"blueprint_path,omitempty"`
	BaseBranch        string                   `json:"base_branch,omitempty"`
	IntegrationBranch string                   `json:"integration_branch,omitempty"`
	MergePolicy       string                   `json:"merge_policy"`
	MaxConcurrency    int                      `json:"max_concurrency,omitempty"`
	FailFast          *bool                    `json:"fail_fast,omitempty"`
	SingleTask        bool                     `json:"single_task,omitempty"`
	Status            string                   `json:"status"`
	RuleSnapshotHash  string                   `json:"rule_snapshot_hash,omitempty"`
	RuleHashes        map[string]string        `json:"rule_hashes,omitempty"`
	StartedAt         string                   `json:"started_at"`
	UpdatedAt         string                   `json:"updated_at"`
	TotalDurationMS   int64                    `json:"total_duration_ms,omitempty"`
	PostRun           *PostRunResult           `json:"post_run,omitempty"`
	Nodes             map[string]*NodeRunState `json:"nodes"`
}

// DefaultStateDir returns the default directory storing blueprint run states under rootDir.
func DefaultStateDir(rootDir string) string {
	return filepath.Join(rootDir, config.LoopDirName, "state", "blueprints")
}

// ResolveStateDir returns the effective blueprint state directory, honoring an optional override.
// Relative overrides resolve against rootDir.
func ResolveStateDir(rootDir, override string) string {
	trimmed := strings.TrimSpace(override)
	if trimmed == "" {
		return DefaultStateDir(rootDir)
	}
	if filepath.IsAbs(trimmed) {
		return filepath.Clean(trimmed)
	}
	return filepath.Join(rootDir, filepath.FromSlash(trimmed))
}

// RunStatePath returns <stateDir>/<name>/run.json.
func RunStatePath(rootDir, stateDir, bpName string) (string, error) {
	if err := validateBlueprintStateName(bpName); err != nil {
		return "", err
	}
	return filepath.Join(ResolveStateDir(rootDir, stateDir), bpName, "run.json"), nil
}

func validateBlueprintStateName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || trimmed != name || strings.Contains(name, "/") {
		return fmt.Errorf("invalid blueprint name %q", name)
	}
	return sandbox.ValidateTaskName(name)
}

// SaveRunState atomically persists BlueprintRunState to run.json.
func SaveRunState(rootDir, stateDir string, st *BlueprintRunState) error {
	if st == nil {
		return fmt.Errorf("blueprint run state is nil")
	}
	p, err := RunStatePath(rootDir, stateDir, st.Name)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if st.StartedAt == "" {
		st.StartedAt = now
	}
	st.UpdatedAt = now
	if st.Nodes == nil {
		st.Nodes = make(map[string]*NodeRunState)
	}
	return state.SaveJSON(p, st)
}

// WriteFileAtomic publishes data to path by writing, syncing, closing, and renaming
// a temporary file in the same directory so overwrites never leave partial files.
func WriteFileAtomic(p string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(p)
	base := filepath.Base(p)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, "."+base+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", base, err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			// Best-effort cleanup of unpublished temp file after write/rename failure.
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close() // Closing failed temp file before removal.
		return fmt.Errorf("write temp file %s: %w", tmpPath, err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close() // Closing failed temp file before removal.
		return fmt.Errorf("chmod temp file %s: %w", tmpPath, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close() // Closing failed temp file before removal.
		return fmt.Errorf("sync temp file %s: %w", tmpPath, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, p); err != nil {
		return fmt.Errorf("rename %s -> %s: %w", tmpPath, p, err)
	}
	cleanup = false
	return nil
}

func readRunStateFile(p string) (*BlueprintRunState, error) {
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("read blueprint run state %s: %w", p, err)
	}
	var st BlueprintRunState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("parse blueprint run state %s: %w", p, err)
	}
	if st.Nodes == nil {
		st.Nodes = make(map[string]*NodeRunState)
	}
	return &st, nil
}

// LoadRunState reads a persisted BlueprintRunState from disk.
func LoadRunState(rootDir, stateDir, bpName string) (*BlueprintRunState, error) {
	p, err := RunStatePath(rootDir, stateDir, bpName)
	if err != nil {
		return nil, err
	}
	return readRunStateFile(p)
}

// ListRunStates returns all persisted blueprint run states under the resolved stateDir, sorted by name.
func ListRunStates(rootDir, stateDir string) ([]*BlueprintRunState, error) {
	dir := ResolveStateDir(rootDir, stateDir)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read blueprint state dir %s: %w", dir, err)
	}
	var out []*BlueprintRunState
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		p := filepath.Join(dir, entry.Name(), "run.json")
		if _, statErr := os.Stat(p); os.IsNotExist(statErr) {
			continue
		}
		st, err := readRunStateFile(p)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	slices.SortFunc(out, func(a, b *BlueprintRunState) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}
