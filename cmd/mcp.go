package cmd

import (
	"github.com/spf13/cobra"

	"github.com/artisticbones/workflows/pkg/mcp"
)

var mcpCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Start looper as a stdio MCP Server",
	Long:  "Start stdio MCP. Pin a project with --dir, or resolve project_dir or a unique client root per request.",
	RunE: func(cmd *cobra.Command, args []string) error {
		if !cmd.Flags().Changed("dir") {
			return mcp.ServeStdio("")
		}
		return mcp.ServeStdio(workingDir())
	},
}

func init() {
	rootCmd.AddCommand(mcpCmd)
}
