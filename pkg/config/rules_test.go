package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestComputeRuleSnapshot(t *testing.T) {
	t.Run("empty dir returns empty hash", func(t *testing.T) {
		dir := t.TempDir()
		snap, hashes, err := ComputeRuleSnapshot(dir)
		require.NoError(t, err)
		require.Empty(t, snap)
		require.Empty(t, hashes)
	})

	t.Run("tracks config agents and skills deterministically", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loop"), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".agents", "skills", "demo"), 0o755))

		cfgPath := filepath.Join(dir, ".loop", "config.yaml")
		agentsPath := filepath.Join(dir, "AGENTS.md")
		skillPath := filepath.Join(dir, ".agents", "skills", "demo", "SKILL.md")

		require.NoError(t, os.WriteFile(cfgPath, []byte("version: '1'\n"), 0o644))
		require.NoError(t, os.WriteFile(agentsPath, []byte("# Rules v1\n"), 0o644))
		require.NoError(t, os.WriteFile(skillPath, []byte("# Skill v1\n"), 0o644))

		snap1, hashes1, err := ComputeRuleSnapshot(dir)
		require.NoError(t, err)
		require.Len(t, snap1, 64)
		require.Len(t, hashes1, 3)
		require.Contains(t, hashes1, ".loop/config.yaml")
		require.Contains(t, hashes1, "AGENTS.md")
		require.Contains(t, hashes1, ".agents/skills/demo/SKILL.md")

		snap2, _, err := ComputeRuleSnapshot(dir)
		require.NoError(t, err)
		require.Equal(t, snap1, snap2)

		require.NoError(t, os.WriteFile(agentsPath, []byte("# Rules v2\n"), 0o644))
		snap3, hashes3, err := ComputeRuleSnapshot(dir)
		require.NoError(t, err)
		require.NotEqual(t, snap1, snap3)
		require.NotEqual(t, hashes1["AGENTS.md"], hashes3["AGENTS.md"])
		require.Equal(t, hashes1[".loop/config.yaml"], hashes3[".loop/config.yaml"])
	})
}
