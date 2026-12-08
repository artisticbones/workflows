package gate

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/report"
	"github.com/artisticbones/workflows/pkg/sandbox"
)

// DoctorReport holds structured environment and config health diagnostics.
type DoctorReport struct {
	RootDir           string `json:"root_dir"`
	GitOK             bool   `json:"git_ok"`
	GitVersion        string `json:"git_version,omitempty"`
	GitError          string `json:"git_error,omitempty"`
	IsGitRepo         bool   `json:"is_git_repo"`
	ConfigOK          bool   `json:"config_ok"`
	ConfigError       string `json:"config_error,omitempty"`
	TestCmd           string `json:"test_cmd,omitempty"`
	MaxRounds         int    `json:"max_rounds,omitempty"`
	TestCmdBinary     string `json:"test_cmd_binary,omitempty"`
	TestCmdExecutable bool   `json:"test_cmd_executable"`
	TestCmdError      string `json:"test_cmd_error,omitempty"`
}

// Healthy returns true when all mandatory checks pass.
func (r *DoctorReport) Healthy() bool {
	if !r.GitOK || !r.ConfigOK {
		return false
	}
	if r.TestCmdBinary != "" && !r.TestCmdExecutable {
		return false
	}
	return true
}

// RunDoctor checks git, git work-tree status, config validity, and test_cmd executability.
func RunDoctor(ctx context.Context, rootDir string) *DoctorReport {
	rep := &DoctorReport{RootDir: rootDir}

	if out, err := exec.CommandContext(ctx, "git", "--version").CombinedOutput(); err != nil {
		rep.GitError = err.Error()
	} else {
		rep.GitOK = true
		rep.GitVersion = strings.TrimSpace(string(out))
	}

	if isGitRepo(ctx, rootDir) {
		rep.IsGitRepo = true
	}

	cfg, err := config.Load(rootDir)
	if err != nil {
		rep.ConfigError = err.Error()
		return rep
	}
	rep.ConfigOK = true
	rep.TestCmd = cfg.Gates.TestCmd
	rep.MaxRounds = cfg.CircuitBreaker.MaxRounds

	if bin := extractCommandBinary(cfg.Gates.TestCmd); bin != "" {
		rep.TestCmdBinary = bin
		if err := checkExecutable(rootDir, bin); err != nil {
			rep.TestCmdError = err.Error()
		} else {
			rep.TestCmdExecutable = true
		}
	}
	return rep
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

func resolveTaskWorkspace(ctx context.Context, rootDir, taskName string) (string, sandbox.Manager) {
	workDir := rootDir
	if !isGitRepo(ctx, rootDir) {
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

func checkExecutable(rootDir, bin string) error {
	if strings.ContainsAny(bin, `/\`) && !filepath.IsAbs(bin) {
		candidate := filepath.Join(rootDir, bin)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return nil
		}
	}
	_, err := exec.LookPath(bin)
	return err
}

func extractCommandBinary(cmd string) string {
	for _, token := range strings.Fields(cmd) {
		if strings.Contains(token, "=") && !strings.HasPrefix(token, "-") {
			continue
		}
		return strings.Trim(token, `"'`)
	}
	return ""
}
