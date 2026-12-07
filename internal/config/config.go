package config

import (
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

const (
	LoopDirName    = ".loop"
	ConfigFileName = "config.yaml"
)

// Config represents .loop/config.yaml.
type Config struct {
	Version        string               `yaml:"version"`
	Gates          GatesConfig          `yaml:"gates"`
	CircuitBreaker CircuitBreakerConfig `yaml:"circuit_breaker"`
	Agents         AgentsConfig         `yaml:"agents"`
}

// GatesConfig configures deterministic verification commands and protected files.
type GatesConfig struct {
	TimeoutSec     int      `yaml:"timeout_sec"`
	LintCmd        string   `yaml:"lint_cmd"`
	TestCmd        string   `yaml:"test_cmd"`
	ProtectedRegex []string `yaml:"protected_regex"`
}

// CircuitBreakerConfig configures loop termination and regression rollback.
type CircuitBreakerConfig struct {
	MaxRounds            int  `yaml:"max_rounds"`
	StopOnSameError      bool `yaml:"stop_on_same_error"`
	RollbackOnRegression bool `yaml:"rollback_on_regression"`
}

// AgentsConfig configures headless CLI adapters for outer-loop execution.
type AgentsConfig struct {
	Default  string              `yaml:"default"`
	Roles    map[string]string   `yaml:"roles"`
	Commands map[string][]string `yaml:"commands"`
}

// DefaultConfig returns the baseline configuration for looper.
func DefaultConfig() *Config {
	return &Config{
		Version: "1",
		Gates: GatesConfig{
			TimeoutSec: 120,
			LintCmd:    "go vet ./...",
			TestCmd:    "go test -v ./...",
			ProtectedRegex: []string{
				`^\.loop/SPEC\.md$`,
				`_test\.go$`,
			},
		},
		CircuitBreaker: CircuitBreakerConfig{
			MaxRounds:            5,
			StopOnSameError:      true,
			RollbackOnRegression: true,
		},
		Agents: AgentsConfig{
			Default: "claude",
			Roles: map[string]string{
				"gen_test": "claude",
				"fix_code": "gemini",
			},
			Commands: map[string][]string{
				"claude": {"claude", "-p", "{{PROMPT}}", "--permission-mode", "acceptEdits"},
				"gemini": {"gemini", "-p", "{{PROMPT}}", "-y"},
				"codex":  {"codex", "exec", "{{PROMPT}}", "--full-auto"},
				"aider":  {"aider", "--yes-always", "--no-auto-commits", "--message-file", "{{PROMPT_FILE}}"},
			},
		},
	}
}

// ConfigPath returns the path to .loop/config.yaml under rootDir.
func ConfigPath(rootDir string) string {
	return filepath.Join(rootDir, LoopDirName, ConfigFileName)
}

// InitDefault creates .loop/config.yaml, .loop/SPEC.md, and .loop/AGENTS.md if missing.
func InitDefault(rootDir string) ([]string, error) {
	loopDir := filepath.Join(rootDir, LoopDirName)
	if err := os.MkdirAll(loopDir, 0o755); err != nil {
		return nil, fmt.Errorf("create %s: %w", loopDir, err)
	}

	var created []string
	cfgPath := ConfigPath(rootDir)
	if _, err := os.Stat(cfgPath); os.IsNotExist(err) {
		data, err := yaml.Marshal(DefaultConfig())
		if err != nil {
			return nil, fmt.Errorf("marshal default config: %w", err)
		}
		if err := os.WriteFile(cfgPath, data, 0o644); err != nil {
			return nil, fmt.Errorf("write %s: %w", cfgPath, err)
		}
		created = append(created, filepath.Join(LoopDirName, ConfigFileName))
	}

	templates := map[string]string{
		"SPEC.md":   defaultSpecTemplate,
		"AGENTS.md": defaultAgentsTemplate,
	}
	for name, content := range templates {
		p := filepath.Join(loopDir, name)
		if _, err := os.Stat(p); os.IsNotExist(err) {
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				return nil, fmt.Errorf("write %s: %w", p, err)
			}
			created = append(created, filepath.Join(LoopDirName, name))
		}
	}

	return created, nil
}

// Load reads and parses .loop/config.yaml from rootDir.
func Load(rootDir string) (*Config, error) {
	cfgPath := ConfigPath(rootDir)
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", cfgPath, err)
	}
	cfg := DefaultConfig()
	if err := yaml.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", cfgPath, err)
	}
	if cfg.Gates.TimeoutSec <= 0 {
		cfg.Gates.TimeoutSec = 120
	}
	if cfg.CircuitBreaker.MaxRounds <= 0 {
		cfg.CircuitBreaker.MaxRounds = 5
	}
	return cfg, nil
}

const defaultSpecTemplate = `# SPEC: [Feature Name]

## 1. Context & Goal
- Problem:
- Goal:

## 2. Requirements (EARS)
- REQ-01: WHEN ..., THE SYSTEM SHALL ...

## 3. Acceptance Criteria (BDD)
| ID | Scenario | Given | When | Then |
| :--- | :--- | :--- | :--- | :--- |
| AC-01 | Happy path | | | |
`

const defaultAgentsTemplate = `# AGENTS.md - Loop Engineering Guidelines

1. Zero-Interruption: Do not ask questions; resolve ambiguities using repository conventions.
2. Protected Files: Never modify test files (*_test.go) or .loop/SPEC.md during fix rounds.
3. Minimal Diff: Only change code directly required to pass deterministic gates.
`
