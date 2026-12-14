// Package cmd provides thin Cobra CLI entrypoints delegating to pkg/ engines.
package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
)

var targetDir string

var rootCmd = &cobra.Command{
	Use:   "looper",
	Short: "CLI + MCP dual-mode deterministic closed-loop execution engine",
	PersistentPreRun: func(cmd *cobra.Command, _ []string) {
		// Flag parsing and positional argument checks have already succeeded.
		cmd.SilenceUsage = true
	},
}

func init() {
	rootCmd.PersistentFlags().StringVarP(&targetDir, "dir", "C", "", "Target project directory (defaults to current working directory)")
}

// Execute runs the root Cobra command.
func Execute() {
	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func workingDir() string {
	if targetDir != "" {
		if abs, err := filepath.Abs(targetDir); err == nil {
			return abs
		}
		return targetDir
	}
	dir, err := os.Getwd()
	if err != nil {
		return "."
	}
	return dir
}

func printJSON(v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal json: %w", err)
	}
	fmt.Println(string(b))
	return nil
}
