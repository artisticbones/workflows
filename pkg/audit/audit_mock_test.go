//go:build mock

package audit

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/artisticbones/workflows/pkg/config"
)

func mockPrintFileCmd(path string) []string {
	if runtime.GOOS == "windows" {
		return []string{"cmd", "/C", "type " + path}
	}
	return []string{"sh", "-c", "cat " + path}
}

func TestAudit_MockAgentVerdicts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		agentOutput  string
		wantErr      bool
		wantHighRisk bool
		wantFindings int
	}{
		{
			name:         "mock clean verdict passes with zero findings",
			agentOutput:  `{"has_high_risk":false,"findings":[]}`,
			wantHighRisk: false,
			wantFindings: 0,
		},
		{
			name:         "mock noisy stdout with fenced HIGH finding triggers HasHighRisk",
			agentOutput:  "{\"level\":\"info\",\"msg\":\"starting\"}\n```json\n{\"has_high_risk\":false,\"findings\":[{\"severity\":\"HIGH\",\"sources\":[\".loop/AGENTS.md\",\"SKILL.md\"],\"conflict\":\"interactive vs zero-interruption\",\"reason\":\"contradictory rules\"}]}\n```\n",
			wantHighRisk: true,
			wantFindings: 1,
		},
		{
			name:        "mock invalid non-JSON output returns parse error",
			agentOutput: "Looks fine to me!",
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			_, err := config.InitWithOptions(dir, config.InitOptions{Lang: "go"})
			require.NoError(t, err)

			outFile := filepath.Join(t.TempDir(), "agent_out.txt")
			require.NoError(t, os.WriteFile(outFile, []byte(tt.agentOutput), 0o644))

			cfg := config.DefaultConfig()
			cfg.Agents.AuditCommands["mock"] = mockPrintFileCmd(outFile)
			raw, err := yaml.Marshal(cfg)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(config.ConfigPath(dir), raw, 0o644))

			rep, err := Run(context.Background(), dir, Options{AgentName: "mock"})
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantHighRisk, rep.HasHighRisk)
			require.Len(t, rep.Findings, tt.wantFindings)
		})
	}
}
