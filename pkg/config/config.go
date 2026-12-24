// Package config manages .loop/config.yaml, language presets, and agent guidelines.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	// LoopDirName is the directory storing looper configuration, specs, and runtime state.
	LoopDirName = ".loop"
	// DefaultWorktreeDir keeps new task worktrees inside the project.
	DefaultWorktreeDir = LoopDirName + "/worktrees"
	// ConfigFileName is the configuration filename inside LoopDirName.
	ConfigFileName = "config.yaml"
	// defaultAgentTimeoutSec is the default per-invocation timeout for external Agent CLIs.
	defaultAgentTimeoutSec = 600
	// SessionGuidelines is the shared soft behavioral instruction injected into agent sessions.
	SessionGuidelines = `- 不要向用户提问，遇到歧义直接按现有代码上下文自主决策。
- 每个任务的实施都要沿用代码本身风格。
- 改动范围采用最小改动原则，非必要不增加无谓的抽象实体。
- 只关心本身分配到的任务，不触碰无关模块。`
)

// Config represents .loop/config.yaml.
type Config struct {
	Sandbox        SandboxConfig        `yaml:"sandbox"`
	Version        string               `yaml:"version"`
	Language       string               `yaml:"language,omitempty"`
	Gates          GatesConfig          `yaml:"gates"`
	CircuitBreaker CircuitBreakerConfig `yaml:"circuit_breaker"`
	Agents         AgentsConfig         `yaml:"agents"`
	PostRun        *PostRunConfig       `yaml:"post_run,omitempty"`
}

// PostRunConfig configures an optional terminal hook executed once in the main repository
// after a run reaches passed, failed, or paused state.
type PostRunConfig struct {
	Cmd         string  `yaml:"cmd"`
	TimeoutSec  int     `yaml:"timeout_sec,omitempty"`
	FailOnError bool    `yaml:"fail_on_error,omitempty"`
	MinScore    float64 `yaml:"min_score,omitempty"`
}

// Timeout returns the post-run hook timeout duration, defaulting to 120s.
func (p PostRunConfig) Timeout() time.Duration {
	if p.TimeoutSec <= 0 {
		return 120 * time.Second
	}
	return time.Duration(p.TimeoutSec) * time.Second
}

// SandboxConfig controls the parent directory of new task worktrees.
type SandboxConfig struct {
	WorktreeDir string `yaml:"worktree_dir"`
}

// StageConfig defines one ordered verification stage in the pipeline (e.g. unit, mock, smoke, e2e).
type StageConfig struct {
	Name           string `yaml:"name"`
	Cmd            string `yaml:"cmd"`
	ContinueOnFail bool   `yaml:"continue_on_fail,omitempty"`
	AllowEmpty     bool   `yaml:"allow_empty,omitempty"`
}

// GatesConfig configures deterministic verification stages, pre-loop required docs, and protected file patterns.
type GatesConfig struct {
	TimeoutSec      int           `yaml:"timeout_sec"`
	LintCmd         string        `yaml:"lint_cmd"`
	TestCmd         string        `yaml:"test_cmd,omitempty"`
	Stages          []StageConfig `yaml:"stages,omitempty"`
	ProtectedRegex  []string      `yaml:"protected_regex"`
	ProtectNewFiles bool          `yaml:"protect_new_files,omitempty"`
	RequiredDocs    []string      `yaml:"required_docs,omitempty"`
}

// ValidateRequiredDocs verifies that every configured pre-loop document exists and is non-empty.
func (g GatesConfig) ValidateRequiredDocs(rootDir string) error {
	if len(g.RequiredDocs) == 0 {
		return nil
	}
	var problems []string
	for _, rel := range g.RequiredDocs {
		trimmed := strings.TrimSpace(rel)
		if trimmed == "" {
			continue
		}
		target := trimmed
		if !filepath.IsAbs(target) {
			target = filepath.Join(rootDir, filepath.FromSlash(trimmed))
		}
		info, err := os.Stat(target)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s (missing)", trimmed))
			continue
		}
		if info.IsDir() {
			problems = append(problems, fmt.Sprintf("%s (is a directory)", trimmed))
			continue
		}
		raw, err := os.ReadFile(target)
		if err != nil {
			return fmt.Errorf("read required doc %s: %w", trimmed, err)
		}
		if len(strings.TrimSpace(string(raw))) == 0 {
			problems = append(problems, fmt.Sprintf("%s (empty)", trimmed))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("pre-loop required docs not ready: %s", strings.Join(problems, ", "))
	}
	return nil
}

// EffectiveProtectedRegex returns protected_regex merged with exact anchors for all relative required_docs.
func (g GatesConfig) EffectiveProtectedRegex() []string {
	out := append([]string(nil), g.ProtectedRegex...)
	for _, rel := range g.RequiredDocs {
		trimmed := strings.TrimSpace(rel)
		if trimmed == "" || filepath.IsAbs(trimmed) {
			continue
		}
		norm := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(trimmed)), "./")
		pattern := "^" + regexp.QuoteMeta(norm) + "$"
		if !slices.Contains(out, pattern) {
			out = append(out, pattern)
		}
	}
	return out
}

// FormatRequiredDocsSection renders a read-only required docs Markdown section for agent prompts.
func (g GatesConfig) FormatRequiredDocsSection() string {
	if len(g.RequiredDocs) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("\n\n## 前置设计/测试文档（只读，严禁篡改）\n")
	for _, doc := range g.RequiredDocs {
		trimmed := strings.TrimSpace(doc)
		if trimmed == "" {
			continue
		}
		sb.WriteString("- " + trimmed + "\n")
	}
	return sb.String()
}

// EffectiveStages returns configured stages, falling back to a single "unit" stage from TestCmd.
func (g GatesConfig) EffectiveStages() []StageConfig {
	if len(g.Stages) > 0 {
		return g.Stages
	}
	if strings.TrimSpace(g.TestCmd) != "" {
		return []StageConfig{{Name: "unit", Cmd: g.TestCmd}}
	}
	return nil
}

// ValidatedStages checks the actual commands and their keys in persisted evidence.
func (g GatesConfig) ValidatedStages() ([]StageConfig, error) {
	stages := g.EffectiveStages()
	if len(stages) == 0 {
		return nil, fmt.Errorf("no verification stages or test_cmd configured")
	}

	names := make(map[string]bool, len(stages))
	for _, stage := range stages {
		if strings.TrimSpace(stage.Name) == "" || strings.TrimSpace(stage.Cmd) == "" || names[stage.Name] {
			return nil, fmt.Errorf("invalid stage %q: unique name and non-empty command required", stage.Name)
		}
		names[stage.Name] = true
	}
	return stages, nil
}

// Timeout returns the configured gate timeout duration, defaulting to 120s.
func (g GatesConfig) Timeout() time.Duration {
	if g.TimeoutSec <= 0 {
		return 120 * time.Second
	}
	return time.Duration(g.TimeoutSec) * time.Second
}

// CircuitBreakerConfig configures loop termination and regression rollback thresholds.
type CircuitBreakerConfig struct {
	MaxRounds            int  `yaml:"max_rounds"`
	StopOnSameError      bool `yaml:"stop_on_same_error"`
	RollbackOnRegression bool `yaml:"rollback_on_regression"`
}

// AgentsConfig configures headless CLI adapters for outer-loop execution and read-only audits.
type AgentsConfig struct {
	Default                       string              `yaml:"default"`
	TimeoutSec                    int                 `yaml:"timeout_sec,omitempty"`
	Commands                      map[string][]string `yaml:"commands"`
	AuditCommands                 map[string][]string `yaml:"audit_commands,omitempty"`
	CodexDangerouslyBypassSandbox bool                `yaml:"codex_dangerously_bypass_sandbox,omitempty"`
}

var agentAliases = map[string]string{
	"antigravity": "agy",
}

// ResolveAgentCommand resolves an agent name (applying built-in aliases) against the given command table.
// It returns the canonical agent name, the command template, and whether a non-empty entry was found.
func ResolveAgentCommand(commands map[string][]string, agentName string) (string, []string, bool) {
	if tpl, ok := commands[agentName]; ok && len(tpl) > 0 {
		return agentName, tpl, true
	}
	if canonical, hasAlias := agentAliases[strings.ToLower(strings.TrimSpace(agentName))]; hasAlias {
		if tpl, ok := commands[canonical]; ok && len(tpl) > 0 {
			return canonical, tpl, true
		}
	}
	return agentName, nil, false
}

// Timeout returns the configured agent execution timeout duration, defaulting to 600s (10 minutes).
func (a AgentsConfig) Timeout() time.Duration {
	if a.TimeoutSec <= 0 {
		return defaultAgentTimeoutSec * time.Second
	}
	return time.Duration(a.TimeoutSec) * time.Second
}

// InitOptions configures how looper init generates .loop/ files.
type InitOptions struct {
	Lang       string
	AgentsFile string
	Force      bool
}

// LanguageSpec defines a language-specific gate and protection preset.
type LanguageSpec struct {
	Name           string
	LintCmd        string
	TestCmd        string
	Stages         []StageConfig
	ProtectedRegex []string
}

var languageSpecs = []LanguageSpec{
	{
		Name:    "go",
		LintCmd: "go vet ./...",
		TestCmd: "go test -v ./...",
		Stages: []StageConfig{
			{Name: "unit", Cmd: "go test -v -count=1 ./...", ContinueOnFail: false},
			{Name: "mock", Cmd: "go test -v -tags=mock -count=1 ./...", ContinueOnFail: true},
			{Name: "smoke", Cmd: "go test -v -tags=smoke -count=1 ./...", ContinueOnFail: true},
			{Name: "e2e", Cmd: "go test -v -tags=e2e -count=1 ./...", ContinueOnFail: false},
		},
		ProtectedRegex: []string{`^\.loop/SPEC\.md$`, `_test\.go$`},
	},
	{
		Name:    "node",
		LintCmd: "npm run lint --if-present",
		TestCmd: "npm test",
		Stages: []StageConfig{
			{Name: "unit", Cmd: "npm test", ContinueOnFail: false},
			{Name: "mock", Cmd: "npm run test:mock --if-present", ContinueOnFail: true},
			{Name: "smoke", Cmd: "npm run test:smoke --if-present", ContinueOnFail: true},
			{Name: "e2e", Cmd: "npm run test:e2e --if-present", ContinueOnFail: false},
		},
		ProtectedRegex: []string{`^\.loop/SPEC\.md$`, `\.(test|spec)\.(ts|tsx|js|jsx)$`},
	},
	{
		Name:    "python",
		LintCmd: "ruff check .",
		TestCmd: "pytest",
		Stages: []StageConfig{
			{Name: "unit", Cmd: "pytest -m \"not smoke and not e2e\"", ContinueOnFail: false},
			{Name: "mock", Cmd: "pytest -m mock", ContinueOnFail: true},
			{Name: "smoke", Cmd: "pytest -m smoke", ContinueOnFail: true},
			{Name: "e2e", Cmd: "pytest -m e2e", ContinueOnFail: false},
		},
		ProtectedRegex: []string{`^\.loop/SPEC\.md$`, `(^|/)test_.*\.py$`, `_test\.py$`},
	},
	{
		Name:    "rust",
		LintCmd: "cargo clippy -- -D warnings",
		TestCmd: "cargo test",
		Stages: []StageConfig{
			{Name: "unit", Cmd: "cargo test --lib", ContinueOnFail: false},
			{Name: "mock", Cmd: "cargo test --test \"*mock*\"", ContinueOnFail: true},
			{Name: "smoke", Cmd: "cargo test --test \"*smoke*\"", ContinueOnFail: true},
			{Name: "e2e", Cmd: "cargo test --test \"*e2e*\"", ContinueOnFail: false},
		},
		ProtectedRegex: []string{`^\.loop/SPEC\.md$`, `(^|/)tests/.*\.rs$`},
	},
}

var languageAliases = map[string]string{
	"ts": "node",
	"js": "node",
	"py": "python",
	"rs": "rust",
}

// DefaultConfig returns the baseline Go configuration preset.
func DefaultConfig() *Config {
	return ConfigForLanguage("go")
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

	cfg := baseConfig()
	cfg.Language = lang

	for _, spec := range languageSpecs {
		if spec.Name == lang {
			cfg.Gates.LintCmd = spec.LintCmd
			cfg.Gates.TestCmd = spec.TestCmd
			cfg.Gates.Stages = append([]StageConfig(nil), spec.Stages...)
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

// BuildSessionInstructions assembles the shared session guidelines plus optional user AGENTS.md.
func BuildSessionInstructions(rootDir, agentsFile string) (string, error) {
	var sb strings.Builder
	sb.WriteString("## 会话执行指令\n")
	sb.WriteString(SessionGuidelines)

	candidate := strings.TrimSpace(agentsFile)
	if candidate == "" {
		if files := ResolveAgentsFiles(rootDir); len(files) > 0 {
			candidate = files[0]
		}
	}
	if candidate != "" {
		raw, err := os.ReadFile(candidate)
		if err != nil {
			return "", fmt.Errorf("read agents file %s: %w", candidate, err)
		}
		if len(raw) > 0 {
			sb.WriteString("\n\n## Project Guidelines\n")
			sb.Write(raw)
		}
	}
	return sb.String(), nil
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
	written, err := writeFileIfNeeded(ConfigPath(rootDir), data, opts.Force)
	if err != nil {
		return nil, err
	}
	if written {
		created = append(created, filepath.Join(LoopDirName, ConfigFileName))
	}

	written, err = writeFileIfNeeded(filepath.Join(loopDir, "SPEC.md"), []byte(defaultSpecTemplate), opts.Force)
	if err != nil {
		return nil, err
	}
	if written {
		created = append(created, filepath.Join(LoopDirName, "SPEC.md"))
	}

	agentsContent := []byte("# Project Agent Guidelines\n\n" + SessionGuidelines + "\n")
	if opts.AgentsFile != "" {
		raw, err := os.ReadFile(opts.AgentsFile)
		if err != nil {
			return nil, fmt.Errorf("read custom agents file %s: %w", opts.AgentsFile, err)
		}
		agentsContent = raw
	}
	written, err = writeFileIfNeeded(filepath.Join(loopDir, "AGENTS.md"), agentsContent, opts.Force)
	if err != nil {
		return nil, err
	}
	if written {
		created = append(created, filepath.Join(LoopDirName, "AGENTS.md"))
	}

	return created, nil
}

// LoadOptional reads .loop/config.yaml if present, returning (nil, nil) when the file does not exist.
func LoadOptional(rootDir string) (*Config, error) {
	cfg, err := Load(rootDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return cfg, nil
}

// Load reads and parses .loop/config.yaml from rootDir without leaking Go-specific defaults.
func Load(rootDir string) (*Config, error) {
	cfgPath := ConfigPath(rootDir)
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", cfgPath, err)
	}
	cfg := baseConfig()
	if err := yaml.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", cfgPath, err)
	}
	if cfg.Gates.TimeoutSec <= 0 {
		cfg.Gates.TimeoutSec = 120
	}
	if cfg.CircuitBreaker.MaxRounds <= 0 {
		cfg.CircuitBreaker.MaxRounds = 5
	}
	if cfg.Agents.TimeoutSec <= 0 {
		cfg.Agents.TimeoutSec = defaultAgentTimeoutSec
	}
	return cfg, nil
}

func baseConfig() *Config {
	return &Config{
		Version: "1",
		Sandbox: SandboxConfig{WorktreeDir: DefaultWorktreeDir},
		Gates: GatesConfig{
			TimeoutSec: 120,
			RequiredDocs: []string{
				LoopDirName + "/SPEC.md",
				LoopDirName + "/DESIGN.md",
				LoopDirName + "/TEST_PLAN.md",
			},
		},
		CircuitBreaker: CircuitBreakerConfig{
			MaxRounds:            5,
			StopOnSameError:      true,
			RollbackOnRegression: true,
		},
		Agents: defaultAgentsConfig(),
	}
}

// CodexCommand builds the template used by both generated configuration and the adapter.
func CodexCommand(audit, bypass bool, extra ...string) []string {
	args := []string{"codex", "exec"}
	switch {
	case audit:
		args = append(args, "--sandbox", "read-only")
	case bypass:
		args = append(args, "--dangerously-bypass-approvals-and-sandbox")
	default:
		args = append(args, "--approve-for-me")
	}
	args = append(args, extra...)
	return append(args, "--ephemeral", "--skip-git-repo-check", "--color", "never", "-C", "{{WORKDIR}}", "{{PROMPT}}")
}

// AgyCommand builds the Antigravity CLI (agy) command template for headless execution or read-only audit.
func AgyCommand(audit bool, extra ...string) []string {
	var args []string
	if audit {
		args = []string{"agy", "-p", "{{PROMPT}}", "--mode", "plan"}
	} else {
		args = []string{"agy", "-p", "{{PROMPT}}", "--dangerously-skip-permissions"}
	}
	return append(args, extra...)
}

func defaultAgentsConfig() AgentsConfig {
	const stdinInstruction = "Follow the instructions provided on stdin."
	return AgentsConfig{
		Default:    "claude",
		TimeoutSec: defaultAgentTimeoutSec,
		Commands: map[string][]string{
			"claude": {"claude", "-p", stdinInstruction, "--permission-mode", "acceptEdits"},
			"gemini": {"gemini", "-p", stdinInstruction, "-y"},
			"codex":  CodexCommand(false, false),
			"agy":    AgyCommand(false),
		},
		AuditCommands: map[string][]string{
			"claude": {"claude", "-p", stdinInstruction, "--permission-mode", "plan", "--tools", ""},
			"gemini": {"gemini", "-p", stdinInstruction, "--approval-mode", "plan"},
			"codex":  CodexCommand(true, false),
			"agy":    AgyCommand(true),
		},
	}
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
