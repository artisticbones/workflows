package audit

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/artisticbones/workflows/pkg/config"
)

func TestAudit_DetectsPromptAndCommandConflicts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		agentsMD     string
		skillMD      string
		setupConfig  func(*config.Config)
		wantCodes    []ConflictCode
		wantHighRisk bool
	}{
		{
			name:         "AC-11 default init AGENTS.md has no self-conflict",
			agentsMD:     "",
			skillMD:      "",
			wantCodes:    nil,
			wantHighRisk: false,
		},
		{
			name:         "AC-12 no conflicts when rules align",
			agentsMD:     "# AGENTS\n1. Zero-Interruption: do not ask questions.\n2. Never modify test files.\n",
			skillMD:      "# SKILL\nFollow repo conventions and implement the feature.\n",
			wantCodes:    nil,
			wantHighRisk: false,
		},
		{
			name:         "AC-13 detects zero-interruption vs ask confirmation conflict",
			agentsMD:     "# AGENTS\n1. 零打断：不要向用户提问。\n",
			skillMD:      "# SKILL\nAlways ask the user for confirmation before editing.\n",
			wantCodes:    []ConflictCode{ConflictInteraction},
			wantHighRisk: true,
		},
		{
			name:         "AC-14 detects test immutability vs test modification conflict",
			agentsMD:     "# AGENTS\n严禁修改任何测试文件。\n",
			skillMD:      "# SKILL\nIf tests fail, update failing tests to match new output.\n",
			wantCodes:    []ConflictCode{ConflictTestMutation},
			wantHighRisk: true,
		},
		{
			name:     "AC-15 detects python test_cmd vs go protected_regex mismatch",
			agentsMD: "# AGENTS\nNormal rules.\n",
			setupConfig: func(c *config.Config) {
				c.Gates.TestCmd = "pytest"
				c.Gates.ProtectedRegex = []string{`_test\.go$`}
			},
			wantCodes:    []ConflictCode{ConflictProtectedMismatch},
			wantHighRisk: false,
		},
		{
			name:     "AC-16 rejects non-auto --permission-mode plan under zero-interruption",
			agentsMD: "# AGENTS\n不要向用户提问。\n",
			setupConfig: func(c *config.Config) {
				c.Agents.Default = "claude"
				c.Agents.Commands["claude"] = []string{"claude", "-p", "{{PROMPT}}", "--permission-mode", "plan"}
			},
			wantCodes:    []ConflictCode{ConflictCmdInteractive},
			wantHighRisk: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()

			_, err := config.InitWithOptions(dir, config.InitOptions{Lang: "go"})
			require.NoError(t, err)

			if tt.agentsMD != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, ".loop", "AGENTS.md"), []byte(tt.agentsMD), 0o644))
			}
			if tt.skillMD != "" {
				skillDir := filepath.Join(dir, ".codex", "skills", "demo")
				require.NoError(t, os.MkdirAll(skillDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(tt.skillMD), 0o644))
			}
			if tt.setupConfig != nil {
				cfg := config.DefaultConfig()
				tt.setupConfig(cfg)
				raw, err := yaml.Marshal(cfg)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(config.ConfigPath(dir), raw, 0o644))
			}

			rep, err := Run(dir, Options{})
			require.NoError(t, err)
			require.Equal(t, tt.wantHighRisk, rep.HasHighRisk)

			gotCodes := make([]ConflictCode, 0, len(rep.Findings))
			for _, f := range rep.Findings {
				gotCodes = append(gotCodes, f.Code)
			}
			if len(tt.wantCodes) == 0 {
				require.Empty(t, rep.Findings)
			}
			for _, wantCode := range tt.wantCodes {
				require.Contains(t, gotCodes, wantCode)
			}
		})
	}
}
