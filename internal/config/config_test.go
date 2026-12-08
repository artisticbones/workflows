package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfig_InitDefaultAndLoad(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
	}{
		{name: "AC-01 init default and load valid yaml"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()

			created, err := InitDefault(dir)
			if err != nil {
				t.Fatalf("InitDefault() error = %v", err)
			}
			if len(created) != 3 {
				t.Fatalf("InitDefault() created %d files (%v), want 3", len(created), created)
			}

			// Second call must be idempotent and skip existing files.
			createdAgain, err := InitDefault(dir)
			if err != nil {
				t.Fatalf("second InitDefault() error = %v", err)
			}
			if len(createdAgain) != 0 {
				t.Fatalf("second InitDefault() created %v, want 0", createdAgain)
			}

			cfg, err := Load(dir)
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if cfg.CircuitBreaker.MaxRounds != 5 {
				t.Errorf("MaxRounds = %d, want 5", cfg.CircuitBreaker.MaxRounds)
			}
			if len(cfg.Gates.ProtectedRegex) == 0 {
				t.Errorf("ProtectedRegex is empty, want default patterns")
			}
			if got := ConfigPath(dir); got != filepath.Join(dir, ".loop", "config.yaml") {
				t.Errorf("ConfigPath() = %q", got)
			}
		})
	}
}

func TestConfig_MultiLanguageAndCustomAgents(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		markerFile   string
		wantLang     string
		wantTestCmd  string
		customAgents string
	}{
		{
			name:         "auto-detects python and copies custom agent.md",
			markerFile:   "pyproject.toml",
			wantLang:     "python",
			wantTestCmd:  "pytest",
			customAgents: "# Custom Python Agent Rules\nUse pytest.\n",
		},
		{
			name:        "auto-detects node",
			markerFile:  "package.json",
			wantLang:    "node",
			wantTestCmd: "npm test",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, tt.markerFile), []byte("{}"), 0o644); err != nil {
				t.Fatalf("write marker: %v", err)
			}

			var customPath string
			if tt.customAgents != "" {
				customPath = filepath.Join(dir, "my-agent.md")
				if err := os.WriteFile(customPath, []byte(tt.customAgents), 0o644); err != nil {
					t.Fatalf("write custom agent.md: %v", err)
				}
			}

			if _, err := InitWithOptions(dir, InitOptions{Lang: "auto", AgentsFile: customPath}); err != nil {
				t.Fatalf("InitWithOptions() error = %v", err)
			}

			cfg, err := Load(dir)
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if cfg.Language != tt.wantLang {
				t.Errorf("Language = %q, want %q", cfg.Language, tt.wantLang)
			}
			if cfg.Gates.TestCmd != tt.wantTestCmd {
				t.Errorf("TestCmd = %q, want %q", cfg.Gates.TestCmd, tt.wantTestCmd)
			}
			if tt.customAgents != "" {
				got, err := os.ReadFile(filepath.Join(dir, ".loop", "AGENTS.md"))
				if err != nil {
					t.Fatalf("read .loop/AGENTS.md: %v", err)
				}
				if !strings.Contains(string(got), "Custom Python Agent Rules") {
					t.Errorf("custom agents content not applied: %q", string(got))
				}
			}
		})
	}
}
