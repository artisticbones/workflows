// Package cmd provides thin Cobra CLI entrypoints delegating to pkg/ engines.
package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/spf13/cobra"

	"github.com/artisticbones/workflows/internal/runlog"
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

// logged keeps progress on stderr. Cobra reports the actual error once, and
// stdout stays available for JSON, prompts and the MCP protocol.
func logged(run func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		if ctx == nil {
			ctx = context.Background()
		}
		logger := log.With(log.NewLogfmtLogger(log.NewSyncWriter(cmd.ErrOrStderr())),
			"ts", log.DefaultTimestampUTC, "command", cmd.Name())
		cmd.SetContext(runlog.WithLogger(ctx, logger))
		defer cmd.SetContext(ctx)
		start := time.Now()
		_ = level.Info(logger).Log("msg", "command started", "root", workingDir())
		err := run(cmd, args)
		l, status := level.Info(logger), "completed"
		if err != nil {
			l, status = level.Error(logger), "failed"
		}
		_ = l.Log("msg", "command "+status, "duration", time.Since(start).Round(time.Millisecond))
		return err
	}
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
