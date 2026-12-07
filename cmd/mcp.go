package cmd

import (
	"github.com/artisticbones/workflows/internal/mcp"
	"github.com/spf13/cobra"
)

var mcpCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Start looper as a stdio MCP Server",
	RunE: func(cmd *cobra.Command, args []string) error {
		return mcp.ServeStdio(workingDir())
	},
}

func init() {
	rootCmd.AddCommand(mcpCmd)
}
