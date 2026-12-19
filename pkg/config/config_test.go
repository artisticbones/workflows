package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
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
			require.NoError(t, err)
			require.Len(t, created, 3)

			createdAgain, err := InitDefault(dir)
			require.NoError(t, err)
			require.Empty(t, createdAgain)

			overwritten, err := InitWithOptions(dir, InitOptions{Force: true})
			require.NoError(t, err)
			require.Len(t, overwritten, 3)

			cfg, err := Load(dir)
			require.NoError(t, err)
			require.Equal(t, 5, cfg.CircuitBreaker.MaxRounds)
			require.Equal(t, 120, cfg.Gates.TimeoutSec)
			require.Equal(t, 600, cfg.Agents.TimeoutSec)
			require.NotEmpty(t, cfg.Gates.ProtectedRegex)
			for _, name := range []string{"claude", "gemini", "codex", "agy"} {
				require.Contains(t, cfg.Agents.Commands, name)
				require.Contains(t, cfg.Agents.AuditCommands, name)
			}
			require.Equal(t, []string{"agy", "-p", "{{PROMPT}}", "--dangerously-skip-permissions"}, cfg.Agents.Commands["agy"])
			require.Equal(t, []string{"agy", "-p", "{{PROMPT}}", "--mode", "plan"}, cfg.Agents.AuditCommands["agy"])
			require.Contains(t, cfg.Agents.Commands["codex"], "--approve-for-me")
			require.Contains(t, cfg.Agents.Commands["codex"], "--ephemeral")
			require.Contains(t, cfg.Agents.Commands["codex"], "--color")
			require.Contains(t, cfg.Agents.Commands["codex"], "never")
			require.Contains(t, cfg.Agents.Commands["codex"], "-C")
			require.Contains(t, cfg.Agents.Commands["codex"], "{{WORKDIR}}")
			require.Contains(t, cfg.Agents.Commands["codex"], "{{PROMPT}}")
			require.Contains(t, cfg.Agents.AuditCommands["codex"], "--sandbox")
			require.Contains(t, cfg.Agents.AuditCommands["codex"], "read-only")
			require.Contains(t, cfg.Agents.AuditCommands["codex"], "--skip-git-repo-check")
			require.NotContains(t, cfg.Agents.Commands, "aider")
			require.NotContains(t, cfg.Agents.AuditCommands, "aider")
			require.Equal(t, filepath.Join(dir, ".loop", "config.yaml"), ConfigPath(dir))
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
			name:         "AC-09 auto-detects python and copies custom agent.md",
			markerFile:   "pyproject.toml",
			wantLang:     "python",
			wantTestCmd:  "pytest",
			customAgents: "# Custom Python Agent Rules\nUse pytest.\n",
		},
		{
			name:        "AC-10 auto-detects node",
			markerFile:  "package.json",
			wantLang:    "node",
			wantTestCmd: "npm test",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, tt.markerFile), []byte("{}"), 0o644))

			var customPath string
			if tt.customAgents != "" {
				customPath = filepath.Join(dir, "my-agent.md")
				require.NoError(t, os.WriteFile(customPath, []byte(tt.customAgents), 0o644))
			}

			_, err := InitWithOptions(dir, InitOptions{Lang: "auto", AgentsFile: customPath})
			require.NoError(t, err)

			cfg, err := Load(dir)
			require.NoError(t, err)
			require.Equal(t, tt.wantLang, cfg.Language)
			require.Equal(t, tt.wantTestCmd, cfg.Gates.TestCmd)

			if tt.customAgents != "" {
				got, err := os.ReadFile(filepath.Join(dir, ".loop", "AGENTS.md"))
				require.NoError(t, err)
				require.Contains(t, string(got), "Custom Python Agent Rules")
			}
		})
	}
}

func TestConfig_LoadMinimalNonGoDoesNotLeakGoDefaults(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	loopDir := filepath.Join(dir, ".loop")
	require.NoError(t, os.MkdirAll(loopDir, 0o755))

	minimal := "version: \"1\"\nlanguage: python\ngates:\n  test_cmd: pytest\n"
	require.NoError(t, os.WriteFile(filepath.Join(loopDir, "config.yaml"), []byte(minimal), 0o644))

	cfg, err := Load(dir)
	require.NoError(t, err)
	require.Empty(t, cfg.Gates.LintCmd)
	require.NotContains(t, cfg.Gates.ProtectedRegex, `_test\.go$`)
}

func TestGatesConfig_ValidateRequiredDocsAndEffectiveProtectedRegex(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docs", "design.md"), []byte("# Design\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docs", "empty.md"), []byte("   \n\t "), 0o644))

	tests := []struct {
		name        string
		docs        []string
		wantErrText string
	}{
		{name: "empty required_docs list passes", docs: nil},
		{name: "existing non-empty doc passes", docs: []string{"docs/design.md"}},
		{name: "missing doc fails", docs: []string{"docs/missing.md"}, wantErrText: "docs/missing.md (missing)"},
		{name: "empty doc fails", docs: []string{"docs/empty.md"}, wantErrText: "docs/empty.md (empty)"},
		{name: "directory path fails", docs: []string{"docs"}, wantErrText: "docs (is a directory)"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := GatesConfig{RequiredDocs: tt.docs}
			err := g.ValidateRequiredDocs(dir)
			if tt.wantErrText != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.wantErrText)
				return
			}
			require.NoError(t, err)
		})
	}

	g := GatesConfig{
		ProtectedRegex: []string{`_test\.go$`},
		RequiredDocs:   []string{".loop/DESIGN.md", "docs/test-plan.md"},
	}
	protected := g.EffectiveProtectedRegex()
	require.Contains(t, protected, `_test\.go$`)
	require.Contains(t, protected, `^\.loop/DESIGN\.md$`)
	require.Contains(t, protected, `^docs/test-plan\.md$`)
}
