package gate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/report"
	"github.com/artisticbones/workflows/pkg/sandbox"
	"github.com/artisticbones/workflows/pkg/state"
)

// StartTask enforces pre-loop required docs readiness, creates an isolated worktree,
// and syncs any custom required_docs into the worktree baseline commit so they are protected.
func StartTask(ctx context.Context, rootDir, taskName string) (string, error) {
	cfg, err := config.Load(rootDir)
	if err != nil {
		return "", err
	}
	if err := cfg.Gates.ValidateRequiredDocs(rootDir); err != nil {
		return "", err
	}
	sb := sandbox.NewGitManager(rootDir)
	sb.WorktreeDir = cfg.Sandbox.WorktreeDir
	wtPath, err := sb.Create(ctx, taskName)
	if err != nil {
		return "", err
	}
	cleanupOnErr := func(cause error) (string, error) {
		return "", errors.Join(cause, sb.Cleanup(context.WithoutCancel(ctx), taskName, false, true))
	}
	synced, err := SyncRequiredDocs(rootDir, wtPath, cfg.Gates.RequiredDocs)
	if err != nil {
		return cleanupOnErr(err)
	}
	if synced {
		if err := sb.Checkpoint(ctx, wtPath, "loop: sync required docs"); err != nil {
			return cleanupOnErr(fmt.Errorf("checkpoint synced required docs: %w", err))
		}
	}
	if _, err := NewGateRunner(wtPath, cfg, sb).InitWorktree(ctx, taskName); err != nil {
		return cleanupOnErr(err)
	}
	return wtPath, nil
}

// InitWorktree captures a newly created task before any agent can edit or commit files.
func (r *GateRunner) InitWorktree(ctx context.Context, taskName string) (string, error) {
	if r.Sandbox == nil {
		return "", fmt.Errorf("task worktree required")
	}
	base, err := r.Sandbox.HeadCommit(ctx, r.WorkDir)
	if err != nil {
		return "", err
	}
	if err := InitTaskBaselines(r.WorkDir, taskName, r.Config); err != nil {
		return base, err
	}
	return base, state.Save(r.WorkDir, taskName, &state.Evidence{TaskName: taskName, BaseCommit: base})
}

// InitTaskBaselines records the protected-file hashes and exported Go
// signatures used by subsequent DAG or loop gate checks.
func InitTaskBaselines(workDir, taskName string, cfg *config.Config) error {
	if cfg == nil {
		return fmt.Errorf("gate config is required")
	}
	hashes, err := ComputeProtectedHashes(workDir, cfg.Gates.EffectiveProtectedRegex())
	if err != nil {
		return fmt.Errorf("compute protected hashes baseline: %w", err)
	}
	if err := SaveProtectedHashes(workDir, taskName, hashes); err != nil {
		return fmt.Errorf("save protected hashes baseline: %w", err)
	}
	sigs, err := SnapshotExportedSignatures(workDir)
	if err != nil {
		return fmt.Errorf("snapshot exported signatures baseline: %w", err)
	}
	if err := SaveSignatureBaseline(workDir, taskName, sigs); err != nil {
		return fmt.Errorf("save exported signatures baseline: %w", err)
	}
	return nil
}

// CleanupTask enforces the final merge gate when merge is true, then cleans up the task worktree.
func CleanupTask(ctx context.Context, rootDir, taskName string, merge, force bool) error {
	if merge {
		if err := CheckMergeReadyContext(ctx, rootDir, taskName); err != nil {
			return err
		}
	}
	return sandbox.NewGitManager(rootDir).Cleanup(ctx, taskName, merge, force)
}

// SyncRequiredDocs copies relative required_docs located outside .loop/ into wtPath.
// It returns true if at least one file was created or updated.
func SyncRequiredDocs(rootDir, wtPath string, docs []string) (bool, error) {
	synced := false
	loopPrefix := config.LoopDirName + "/"
	for _, rel := range docs {
		trimmed := strings.TrimSpace(rel)
		if trimmed == "" || filepath.IsAbs(trimmed) {
			continue
		}
		norm := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(trimmed)), "./")
		if strings.HasPrefix(norm, loopPrefix) {
			continue
		}
		src := filepath.Join(rootDir, filepath.FromSlash(norm))
		raw, err := os.ReadFile(src)
		if err != nil {
			return false, fmt.Errorf("read required doc %s for worktree sync: %w", trimmed, err)
		}
		dst := filepath.Join(wtPath, filepath.FromSlash(norm))
		if existing, err := os.ReadFile(dst); err == nil && string(existing) == string(raw) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return false, fmt.Errorf("mkdir for required doc %s: %w", trimmed, err)
		}
		if err := os.WriteFile(dst, raw, 0o644); err != nil {
			return false, fmt.Errorf("sync required doc %s to worktree: %w", trimmed, err)
		}
		synced = true
	}
	return synced, nil
}

// CheckMergeReady verifies that all configured pipeline stages completed and REPORT.md exists before merging.
func CheckMergeReady(rootDir, taskName string) error {
	return CheckMergeReadyContext(context.Background(), rootDir, taskName)
}

// CheckMergeReadyContext verifies that all configured pipeline stages completed and REPORT.md exists before merging.
func CheckMergeReadyContext(ctx context.Context, rootDir, taskName string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, err := config.Load(rootDir)
	if err != nil {
		return err
	}
	stages, err := cfg.Gates.ValidatedStages()
	if err != nil {
		return fmt.Errorf("merge blocked: %w", err)
	}

	workDir, sb, err := resolveTaskWorkspace(ctx, rootDir, taskName)
	if err != nil {
		return err
	}

	ev, err := state.Load(workDir, taskName)
	if err != nil {
		return fmt.Errorf("load task evidence for merge check: %w", err)
	}

	var blocked []string
	for _, sc := range stages {
		st, ok := ev.Stages[sc.Name]
		status := state.StagePending
		if ok {
			status = st.Status
		}
		if stageAccepted(sc, status) {
			continue
		}
		blocked = append(blocked, fmt.Sprintf("%s=%s", sc.Name, status))
	}
	if len(blocked) > 0 {
		return fmt.Errorf("merge blocked: incomplete or failed stages (%s)", strings.Join(blocked, ", "))
	}

	if sb != nil {
		if err := sb.CheckVerifiedHead(ctx, workDir, ev.VerifiedCommit); err != nil {
			return err
		}
	}
	reportPath := state.ReportPath(workDir, taskName)
	info, err := os.Stat(reportPath)
	if err != nil || info.IsDir() {
		return fmt.Errorf("merge blocked: delivery report not generated (%s)", reportPath)
	}
	return nil
}

// VerifyTask loads config, resolves an active worktree for taskName if present, and runs VerifyStage.
func VerifyTask(ctx context.Context, rootDir, taskName, stageName string) (*VerifyResult, error) {
	cfg, err := config.Load(rootDir)
	if err != nil {
		return nil, err
	}
	workDir, sb, err := resolveTaskWorkspace(ctx, rootDir, taskName)
	if err != nil {
		return nil, err
	}
	// An unknown task may run local checks, but never owns the caller's Git checkout.
	if workDir == rootDir {
		sb = nil
	}
	return NewGateRunner(workDir, cfg, sb).VerifyStage(ctx, taskName, stageName)
}

// GenerateTaskReport generates and writes .loop/state/<task>/REPORT.md for taskName.
func GenerateTaskReport(ctx context.Context, rootDir, taskName string) (*report.Report, error) {
	workDir, sb, err := resolveTaskWorkspace(ctx, rootDir, taskName)
	if err != nil {
		return nil, err
	}
	evidencePath := state.EvidencePath(workDir, taskName)
	if _, statErr := os.Stat(evidencePath); os.IsNotExist(statErr) {
		if workDir == rootDir {
			dir, err := state.LatestArchive(rootDir, taskName)
			if err != nil {
				return nil, err
			}
			if dir != "" {
				return report.LoadArchive(dir)
			}
		}
		return nil, fmt.Errorf("no execution evidence or archived run found for task %q; run `looper run %s` first", taskName, taskName)
	} else if statErr != nil {
		return nil, fmt.Errorf("stat evidence for report: %w", statErr)
	}
	cfg, err := config.Load(rootDir)
	if err != nil {
		return nil, err
	}
	return report.Generate(ctx, workDir, taskName, cfg, sb)
}

func resolveTaskWorkspace(ctx context.Context, rootDir, taskName string) (string, *sandbox.GitManager, error) {
	if err := sandbox.ValidateTaskName(taskName); err != nil {
		return "", nil, err
	}
	if !isGitRepo(ctx, rootDir) || !hasGitHead(ctx, rootDir) {
		return rootDir, nil, nil
	}
	gm := sandbox.NewGitManager(rootDir)
	dir, err := gm.FindWorktree(ctx, taskName)
	if err != nil {
		return "", nil, err
	}
	if dir == "" {
		dir = rootDir
	}
	return dir, gm, nil
}

func isGitRepo(ctx context.Context, dir string) bool {
	return exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--is-inside-work-tree").Run() == nil
}

func hasGitHead(ctx context.Context, dir string) bool {
	return exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--verify", "HEAD").Run() == nil
}
