package gate

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/artisticbones/workflows/pkg/config"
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
	RequiredDocsOK    bool   `json:"required_docs_ok"`
	RequiredDocsError string `json:"required_docs_error,omitempty"`
}

// Healthy returns true when all mandatory checks pass.
func (r *DoctorReport) Healthy() bool {
	if !r.GitOK || !r.ConfigOK {
		return false
	}
	if r.TestCmdError != "" || (r.TestCmdBinary != "" && !r.TestCmdExecutable) {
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
	stages, err := cfg.Gates.ValidatedStages()
	if err != nil {
		rep.ConfigError = err.Error()
		return rep
	}
	rep.ConfigOK = true
	rep.MaxRounds = cfg.CircuitBreaker.MaxRounds
	var commands, binaries, problems []string
	for _, stage := range stages {
		bin := extractCommandBinary(stage.Cmd)
		commands = append(commands, stage.Cmd)
		binaries = append(binaries, bin)
		if err := checkExecutable(rootDir, bin); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", stage.Name, err))
		}
	}
	rep.TestCmd = strings.Join(commands, " | ")
	rep.TestCmdBinary = strings.Join(binaries, ", ")
	rep.TestCmdError = strings.Join(problems, "; ")
	rep.TestCmdExecutable = len(problems) == 0
	if err := cfg.Gates.ValidateRequiredDocs(rootDir); err != nil {
		rep.RequiredDocsError = err.Error()
	} else {
		rep.RequiredDocsOK = true
	}
	return rep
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
