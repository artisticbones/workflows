package gate

import (
	"context"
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
	wtPath, err := sb.Create(ctx, taskName)
	if err != nil {
		return "", err
	}
	synced, err := syncCustomRequiredDocs(rootDir, wtPath, cfg.Gates.RequiredDocs)
	if err != nil {
		return "", err
	}
	if synced {
		if err := sb.Checkpoint(ctx, wtPath, "loop: sync required docs"); err != nil {
			return "", fmt.Errorf("checkpoint synced required docs: %w", err)
		}
	}
	return wtPath, nil
}

// CleanupTask enforces the final merge gate when merge is true, then cleans up the task worktree.
func CleanupTask(ctx context.Context, rootDir, taskName string, merge, force bool) error {
	if merge {
		if err := CheckMergeReady(rootDir, taskName); err != nil {
			return err
		}
	}
	return sandbox.NewGitManager(rootDir).Cleanup(ctx, taskName, merge, force)
}

func syncCustomRequiredDocs(rootDir, wtPath string, docs []string) (bool, error) {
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
	cfg, err := config.Load(rootDir)
	if err != nil {
		return err
	}
	stages := cfg.Gates.EffectiveStages()
	if len(stages) == 0 {
		return fmt.Errorf("merge blocked: no verification stages configured")
	}

	workDir := resolveWorktreeDir(rootDir, taskName)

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
		if status == state.StagePassed {
			continue
		}
		if sc.ContinueOnFail && status == state.StageRolledBack {
			continue
		}
		blocked = append(blocked, fmt.Sprintf("%s=%s", sc.Name, status))
	}
	if len(blocked) > 0 {
		return fmt.Errorf("merge blocked: incomplete or failed stages (%s)", strings.Join(blocked, ", "))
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
	workDir, sb := resolveTaskWorkspace(ctx, rootDir, taskName)
	return NewGateRunner(workDir, cfg, sb).VerifyStage(ctx, taskName, stageName)
}

// GenerateTaskReport generates and writes .loop/state/<task>/REPORT.md for taskName.
func GenerateTaskReport(ctx context.Context, rootDir, taskName string) (*report.Report, error) {
	cfg, err := config.Load(rootDir)
	if err != nil {
		return nil, err
	}
	workDir, sb := resolveTaskWorkspace(ctx, rootDir, taskName)
	return report.Generate(ctx, workDir, taskName, cfg, sb)
}

func resolveTaskWorkspace(ctx context.Context, rootDir, taskName string) (string, *sandbox.GitManager) {
	if !isGitRepo(ctx, rootDir) || !hasGitHead(ctx, rootDir) {
		return rootDir, nil
	}
	gm := sandbox.NewGitManager(rootDir)
	return resolveWorktreeDirWithManager(gm, rootDir, taskName), gm
}

func resolveWorktreeDir(rootDir, taskName string) string {
	return resolveWorktreeDirWithManager(sandbox.NewGitManager(rootDir), rootDir, taskName)
}

func resolveWorktreeDirWithManager(gm *sandbox.GitManager, rootDir, taskName string) string {
	if taskName != "" {
		if wtPath := gm.WorktreePath(taskName); wtPath != "" {
			if info, err := os.Stat(wtPath); err == nil && info.IsDir() {
				return wtPath
			}
		}
	}
	return rootDir
}

func isGitRepo(ctx context.Context, dir string) bool {
	return exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--is-inside-work-tree").Run() == nil
}

func hasGitHead(ctx context.Context, dir string) bool {
	return exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--verify", "HEAD").Run() == nil
}
