package mcp

import (
	"slices"
	"testing"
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
			wantTools:   []string{"loop_doctor", "loop_verify", "loop_start", "loop_cleanup"},
			wantPrompts: []string{"loop_workflow"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			info := NewServer(t.TempDir())
			registeredTools := info.Server.ListTools()

			for _, want := range tt.wantTools {
				if _, ok := registeredTools[want]; !ok {
					t.Errorf("missing registered MCP tool %q", want)
				}
				if !slices.Contains(info.Tools, want) {
					t.Errorf("missing tool %q in ServerInfo.Tools", want)
				}
			}
			for _, want := range tt.wantPrompts {
				if !slices.Contains(info.Prompts, want) {
					t.Errorf("missing prompt %q in ServerInfo.Prompts", want)
				}
			}
		})
	}
}
