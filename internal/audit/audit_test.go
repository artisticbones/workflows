package audit

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/artisticbones/workflows/internal/config"
	"gopkg.in/yaml.v3"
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
			name:         "no conflicts when rules align",
			agentsMD:     "# AGENTS\n1. Zero-Interruption: do not ask questions.\n2. Never modify test files.\n",
			skillMD:      "# SKILL\nFollow repo conventions and implement the feature.\n",
			wantCodes:    nil,
			wantHighRisk: false,
		},
		{
			name:         "detects zero-interruption vs ask confirmation conflict",
			agentsMD:     "# AGENTS\n1. 零打断：不要向用户提问。\n",
			skillMD:      "# SKILL\nAlways ask the user for confirmation before editing.\n",
			wantCodes:    []ConflictCode{ConflictInteraction},
			wantHighRisk: true,
		},
		{
			name:         "detects test immutability vs test modification conflict",
			agentsMD:     "# AGENTS\n严禁修改任何测试文件。\n",
			skillMD:      "# SKILL\nIf tests fail, update failing tests to match new output.\n",
			wantCodes:    []ConflictCode{ConflictTestMutation},
			wantHighRisk: true,
		},
		{
			name:     "detects python test_cmd vs go protected_regex mismatch",
			agentsMD: "# AGENTS\nNormal rules.\n",
			setupConfig: func(c *config.Config) {
				c.Gates.TestCmd = "pytest"
				c.Gates.ProtectedRegex = []string{`_test\.go$`}
			},
			wantCodes:    []ConflictCode{ConflictProtectedMismatch},
			wantHighRisk: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()

			if _, err := config.InitWithOptions(dir, config.InitOptions{Lang: "go"}); err != nil {
				t.Fatalf("InitWithOptions() error = %v", err)
			}
			if tt.agentsMD != "" {
				p := filepath.Join(dir, ".loop", "AGENTS.md")
				if err := os.WriteFile(p, []byte(tt.agentsMD), 0o644); err != nil {
					t.Fatalf("write AGENTS.md: %v", err)
				}
			}
			if tt.skillMD != "" {
				skillDir := filepath.Join(dir, ".codex", "skills", "demo")
				if err := os.MkdirAll(skillDir, 0o755); err != nil {
					t.Fatalf("mkdir skill: %v", err)
				}
				if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(tt.skillMD), 0o644); err != nil {
					t.Fatalf("write SKILL.md: %v", err)
				}
			}
			if tt.setupConfig != nil {
				cfg := config.DefaultConfig()
				tt.setupConfig(cfg)
				raw, err := yaml.Marshal(cfg)
				if err != nil {
					t.Fatalf("marshal config: %v", err)
				}
				if err := os.WriteFile(config.ConfigPath(dir), raw, 0o644); err != nil {
					t.Fatalf("write config.yaml: %v", err)
				}
			}

			rep, err := Run(dir, Options{})
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if rep.HasHighRisk != tt.wantHighRisk {
				t.Fatalf("HasHighRisk = %v, want %v (findings=%+v)", rep.HasHighRisk, tt.wantHighRisk, rep.Findings)
			}
			for _, wantCode := range tt.wantCodes {
				found := false
				for _, f := range rep.Findings {
					if f.Code == wantCode {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("expected finding code %q, got %+v", wantCode, rep.Findings)
				}
			}
		})
	}
}
