package cmd

import (
	"github.com/spf13/cobra"

	"github.com/artisticbones/workflows/pkg/mcp"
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
