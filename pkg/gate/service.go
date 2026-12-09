package gate

import (
	"context"
	"os"
	"os/exec"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/report"
	"github.com/artisticbones/workflows/pkg/sandbox"
)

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
	workDir := rootDir
	if !isGitRepo(ctx, rootDir) || !hasGitHead(ctx, rootDir) {
		return workDir, nil
	}
	gm := sandbox.NewGitManager(rootDir)
	if taskName != "" {
		if wtPath := gm.WorktreePath(taskName); wtPath != "" {
			if info, err := os.Stat(wtPath); err == nil && info.IsDir() {
				workDir = wtPath
			}
		}
	}
	return workDir, gm
}

func isGitRepo(ctx context.Context, dir string) bool {
	return exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--is-inside-work-tree").Run() == nil
}

func hasGitHead(ctx context.Context, dir string) bool {
	return exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--verify", "HEAD").Run() == nil
}
