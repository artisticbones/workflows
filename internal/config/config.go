package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	LoopDirName    = ".loop"
	ConfigFileName = "config.yaml"
)

// Config represents .loop/config.yaml.
type Config struct {
	Version        string               `yaml:"version"`
	Language       string               `yaml:"language,omitempty"`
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

// InitOptions configures how looper init generates .loop/ files.
type InitOptions struct {
	Lang       string
	AgentsFile string
	Force      bool
}

// DefaultConfig returns the baseline Go configuration for looper.
func DefaultConfig() *Config {
	return ConfigForLanguage("go")
}

// LanguageSpec defines a language-specific gate and protection preset.
type LanguageSpec struct {
	Name               string
	LintCmd            string
	TestCmd            string
	ProtectedRegex     []string
	TestCmdKeywords    []string
	TestFileExtensions []string
}

var languageSpecs = []LanguageSpec{
	{
		Name:               "go",
		LintCmd:            "go vet ./...",
		TestCmd:            "go test -v ./...",
		ProtectedRegex:     []string{`^\.loop/SPEC\.md$`, `_test\.go$`},
		TestCmdKeywords:    []string{"go test"},
		TestFileExtensions: []string{".go"},
	},
	{
		Name:               "node",
		LintCmd:            "npm run lint --if-present",
		TestCmd:            "npm test",
		ProtectedRegex:     []string{`^\.loop/SPEC\.md$`, `\.(test|spec)\.(ts|tsx|js|jsx)$`},
		TestCmdKeywords:    []string{"npm test", "vitest", "jest"},
		TestFileExtensions: []string{"ts", "js"},
	},
	{
		Name:               "python",
		LintCmd:            "ruff check .",
		TestCmd:            "pytest",
		ProtectedRegex:     []string{`^\.loop/SPEC\.md$`, `(^|/)test_.*\.py$`, `_test\.py$`},
		TestCmdKeywords:    []string{"pytest"},
		TestFileExtensions: []string{".py"},
	},
	{
		Name:               "rust",
		LintCmd:            "cargo clippy -- -D warnings",
		TestCmd:            "cargo test",
		ProtectedRegex:     []string{`^\.loop/SPEC\.md$`, `(^|/)tests/.*\.rs$`},
		TestCmdKeywords:    []string{"cargo test"},
		TestFileExtensions: []string{".rs"},
	},
}

var languageAliases = map[string]string{
	"ts": "node",
	"js": "node",
	"py": "python",
	"rs": "rust",
}

// ConfigForLanguage returns a language-tailored configuration preset.
func ConfigForLanguage(lang string) *Config {
	lang = strings.ToLower(strings.TrimSpace(lang))
	if alias, ok := languageAliases[lang]; ok {
		lang = alias
	}
	if lang == "" {
		lang = "go"
	}

	cfg := &Config{
		Version:  "1",
		Language: lang,
		Gates: GatesConfig{
			TimeoutSec: 120,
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

	for _, spec := range languageSpecs {
		if spec.Name == lang {
			cfg.Gates.LintCmd = spec.LintCmd
			cfg.Gates.TestCmd = spec.TestCmd
			cfg.Gates.ProtectedRegex = append([]string(nil), spec.ProtectedRegex...)
			return cfg
		}
	}

	cfg.Language = "generic"
	cfg.Gates.LintCmd = ""
	cfg.Gates.TestCmd = "make test"
	cfg.Gates.ProtectedRegex = []string{`^\.loop/SPEC\.md$`}
	return cfg
}

// MatchLanguageByTestCmd finds the LanguageSpec matching testCmd keywords.
func MatchLanguageByTestCmd(testCmd string) (LanguageSpec, bool) {
	lower := strings.ToLower(testCmd)
	for _, spec := range languageSpecs {
		for _, kw := range spec.TestCmdKeywords {
			if strings.Contains(lower, kw) {
				return spec, true
			}
		}
	}
	return LanguageSpec{}, false
}

// DetectLanguage infers the project language from marker files in rootDir.
func DetectLanguage(rootDir string) string {
	checks := []struct {
		file string
		lang string
	}{
		{"go.mod", "go"},
		{"package.json", "node"},
		{"pyproject.toml", "python"},
		{"requirements.txt", "python"},
		{"Cargo.toml", "rust"},
	}
	for _, c := range checks {
		if _, err := os.Stat(filepath.Join(rootDir, c.file)); err == nil {
			return c.lang
		}
	}
	return "generic"
}

// ConfigPath returns the path to .loop/config.yaml under rootDir.
func ConfigPath(rootDir string) string {
	return filepath.Join(rootDir, LoopDirName, ConfigFileName)
}

// ResolveAgentsFiles returns existing AGENTS.md / agent.md paths relevant to rootDir.
func ResolveAgentsFiles(rootDir string) []string {
	candidates := []string{
		filepath.Join(rootDir, LoopDirName, "AGENTS.md"),
		filepath.Join(rootDir, "AGENTS.md"),
		filepath.Join(rootDir, "agent.md"),
	}
	var found []string
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			found = append(found, p)
		}
	}
	return found
}

// InitDefault creates .loop/config.yaml, .loop/SPEC.md, and .loop/AGENTS.md if missing.
func InitDefault(rootDir string) ([]string, error) {
	return InitWithOptions(rootDir, InitOptions{})
}

// InitWithOptions initializes .loop/ using a language preset and optional custom AGENTS.md.
func InitWithOptions(rootDir string, opts InitOptions) ([]string, error) {
	loopDir := filepath.Join(rootDir, LoopDirName)
	if err := os.MkdirAll(loopDir, 0o755); err != nil {
		return nil, fmt.Errorf("create %s: %w", loopDir, err)
	}

	lang := strings.TrimSpace(opts.Lang)
	if lang == "" || strings.EqualFold(lang, "auto") {
		lang = DetectLanguage(rootDir)
	}

	var created []string
	data, err := yaml.Marshal(ConfigForLanguage(lang))
	if err != nil {
		return nil, fmt.Errorf("marshal config: %w", err)
	}
	if written, err := writeFileIfNeeded(ConfigPath(rootDir), data, opts.Force); err != nil {
		return nil, err
	} else if written {
		created = append(created, filepath.Join(LoopDirName, ConfigFileName))
	}

	if written, err := writeFileIfNeeded(filepath.Join(loopDir, "SPEC.md"), []byte(defaultSpecTemplate), false); err != nil {
		return nil, err
	} else if written {
		created = append(created, filepath.Join(LoopDirName, "SPEC.md"))
	}

	agentsContent := []byte(defaultAgentsTemplate)
	if opts.AgentsFile != "" {
		raw, err := os.ReadFile(opts.AgentsFile)
		if err != nil {
			return nil, fmt.Errorf("read custom agents file %s: %w", opts.AgentsFile, err)
		}
		agentsContent = raw
	}
	if written, err := writeFileIfNeeded(filepath.Join(loopDir, "AGENTS.md"), agentsContent, opts.AgentsFile != "" && opts.Force); err != nil {
		return nil, err
	} else if written {
		created = append(created, filepath.Join(LoopDirName, "AGENTS.md"))
	}

	return created, nil
}

func writeFileIfNeeded(path string, content []byte, overwrite bool) (bool, error) {
	if _, err := os.Stat(path); err == nil && !overwrite {
		return false, nil
	} else if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("stat %s: %w", path, err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		return false, fmt.Errorf("write %s: %w", path, err)
	}
	return true, nil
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

const defaultAgentsTemplate = `# Project Agent Guidelines

- 不要向用户提问，遇到歧义直接按项目既有实现决策。
- 每个任务的实施都要沿用代码本身风格。
- 改动范围采用最小改动原则，非必要不增加无谓的抽象实体。
- 只关心本身分配到的任务，不顺手修改无关逻辑。
`
