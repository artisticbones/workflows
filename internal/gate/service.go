package gate

import (
	"context"
	"os"
	"os/exec"
	"strings"

	"github.com/artisticbones/workflows/internal/config"
	"github.com/artisticbones/workflows/internal/sandbox"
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

	if err := exec.CommandContext(ctx, "git", "-C", rootDir, "rev-parse", "--is-inside-work-tree").Run(); err == nil {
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

	if fields := strings.Fields(cfg.Gates.TestCmd); len(fields) > 0 {
		rep.TestCmdBinary = fields[0]
		if _, err := exec.LookPath(fields[0]); err != nil {
			rep.TestCmdError = err.Error()
		} else {
			rep.TestCmdExecutable = true
		}
	}
	return rep
}

// VerifyTask loads config, resolves an active worktree for taskName if present, and runs Verify.
func VerifyTask(ctx context.Context, rootDir, taskName string) (*VerifyResult, error) {
	cfg, err := config.Load(rootDir)
	if err != nil {
		return nil, err
	}
	sb := sandbox.NewGitManager(rootDir)
	workDir := rootDir
	if taskName != "" {
		if wtPath := sb.WorktreePath(taskName); wtPath != "" {
			if info, err := os.Stat(wtPath); err == nil && info.IsDir() {
				workDir = wtPath
			}
		}
	}
	return NewGateRunner(workDir, cfg, sb).Verify(ctx, taskName)
}
