package cmd

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/artisticbones/workflows/pkg/gate"
)

var doctorJSON bool

var doctorCmd = &cobra.Command{
	Use:   "doctor",
	Short: "Check git, repository status, and .loop/config.yaml health",
	RunE: logged(func(cmd *cobra.Command, args []string) error {
		rep := gate.RunDoctor(cmd.Context(), workingDir())

		if doctorJSON {
			if err := printJSON(rep); err != nil {
				return err
			}
		} else {
			if rep.GitOK {
				fmt.Printf("[PASS] %s\n", rep.GitVersion)
			} else {
				fmt.Printf("[FAIL] git: %s\n", rep.GitError)
			}

			if rep.IsGitRepo {
				fmt.Println("[PASS] git repository detected")
			} else {
				fmt.Println("[WARN] current directory is not a git repository (worktree & guard disabled)")
			}

			fmt.Println()
			if rep.ConfigOK {
				fmt.Printf("[PASS] config loaded (max_rounds=%d, stage_commands=%q)\n", rep.MaxRounds, rep.TestCmd)
				fmt.Println()
				if rep.RequiredDocsOK {
					fmt.Println("[PASS] pre-loop required_docs ready")
				} else if rep.RequiredDocsError != "" {
					fmt.Printf("[WARN] %s\n", rep.RequiredDocsError)
				}
			} else {
				fmt.Printf("[FAIL] config: %s\n", rep.ConfigError)
			}

			if rep.TestCmdError != "" {
				fmt.Printf("[FAIL] stage commands: %s\n", rep.TestCmdError)
			} else if rep.TestCmdExecutable {
				fmt.Printf("[PASS] stage executables found: %s\n", rep.TestCmdBinary)
			}

			if rep.AgentError != "" {
				if len(rep.AgentAlternatives) > 0 {
					fmt.Printf("[WARN] agent %q not executable (%s); installed alternatives: %s\n", rep.AgentDefault, rep.AgentError, strings.Join(rep.AgentAlternatives, ", "))
				} else {
					fmt.Printf("[WARN] agent %q not executable (%s)\n", rep.AgentDefault, rep.AgentError)
				}
			} else if rep.AgentExecutable {
				fmt.Printf("[PASS] agent executable found: %s (%s)\n", rep.AgentDefault, rep.AgentBinary)
			}
		}

		if !rep.Healthy() {
			return fmt.Errorf("doctor checks failed")
		}
		return nil
	}),
}

func init() {
	doctorCmd.Flags().BoolVar(&doctorJSON, "json", false, "Output structured DoctorReport JSON")
	rootCmd.AddCommand(doctorCmd)
}
