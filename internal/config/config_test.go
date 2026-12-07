package config

import (
	"path/filepath"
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
