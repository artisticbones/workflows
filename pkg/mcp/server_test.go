package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewServer_RegistersToolsAndPrompts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		wantTools   []string
		wantPrompts []string
	}{
		{
			name:        "AC-08 registers core looper tools and workflow prompt",
			wantTools:   []string{"loop_doctor", "loop_verify", "loop_report", "loop_start", "loop_cleanup"},
			wantPrompts: []string{"loop_workflow"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			info := NewServer(t.TempDir())
			registeredTools := info.Server.ListTools()

			for _, want := range tt.wantTools {
				_, ok := registeredTools[want]
				require.True(t, ok, "missing registered MCP tool %q", want)
				require.Contains(t, info.Tools, want)
			}
			rawResp := info.Server.HandleMessage(context.Background(), json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"prompts/list"}`))
			respBytes, err := json.Marshal(rawResp)
			require.NoError(t, err)
			for _, want := range tt.wantPrompts {
				require.Contains(t, info.Prompts, want)
				require.Contains(t, string(respBytes), want)
			}
		})
	}
}

func TestBuildWorkflowPrompt_LoadsUserAgentsMD(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	custom := filepath.Join(dir, "custom-agent.md")
	require.NoError(t, os.WriteFile(custom, []byte("Always keep commits atomic.\n"), 0o644))

	got, err := buildWorkflowPrompt(dir, custom)
	require.NoError(t, err)
	require.Contains(t, got, "不要向用户提问")
	require.Contains(t, got, "Always keep commits atomic.")

	_, err = buildWorkflowPrompt(dir, filepath.Join(dir, "missing.md"))
	require.Error(t, err)
}
