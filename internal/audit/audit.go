package audit

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/artisticbones/workflows/internal/config"
)

// Severity classifies the risk of a detected prompt or command conflict.
type Severity string

const (
	SeverityHigh   Severity = "HIGH"
	SeverityMedium Severity = "MEDIUM"
)

// ConflictCode identifies a specific prompt or command conflict rule.
type ConflictCode string

const (
	ConflictInteraction       ConflictCode = "CONFLICT_INTERACTION"
	ConflictTestMutation      ConflictCode = "CONFLICT_TEST_MUTATION"
	ConflictGitAutoCommit     ConflictCode = "CONFLICT_GIT_AUTOCOMMIT"
	ConflictDependencyScope   ConflictCode = "CONFLICT_DEPENDENCY_SCOPE"
	ConflictCmdInteractive    ConflictCode = "CONFLICT_CMD_INTERACTIVE"
	ConflictProtectedMismatch ConflictCode = "CONFLICT_PROTECTED_MISMATCH"
)

// Finding represents a single detected hedging/conflict between prompts or commands.
type Finding struct {
	Code       ConflictCode `json:"code"`
	Severity   Severity     `json:"severity"`
	Title      string       `json:"title"`
	Sources    []string     `json:"sources"`
	Detail     string       `json:"detail"`
	Suggestion string       `json:"suggestion"`
}

// Report summarizes all scanned files and detected conflicts.
type Report struct {
	ScannedFiles []string  `json:"scanned_files"`
	Findings     []Finding `json:"findings"`
	HasHighRisk  bool      `json:"has_high_risk"`
}

// Options configures which files looper audit scans.
type Options struct {
	ExtraSkills []string
	ExtraAgents []string
}

type doc struct {
	path    string
	content string
}

type rulePair struct {
	code       ConflictCode
	severity   Severity
	title      string
	sideAName  string
	sideARegex *regexp.Regexp
	sideBName  string
	sideBRegex *regexp.Regexp
	suggestion string
}

var conflictPairs = []rulePair{
	{
		code:       ConflictInteraction,
		severity:   SeverityHigh,
		title:      "Zero-interruption rule conflicts with interactive confirmation instruction",
		sideAName:  "no-interruption",
		sideARegex: regexp.MustCompile(`(?i)(零打断|禁止提问|不要向用户提问|do not ask|never ask|zero-interruption)`),
		sideBName:  "ask-confirmation",
		sideBRegex: regexp.MustCompile(`(?i)(ask the user|ask_question|wait for confirmation|确认后|向用户提问|询问用户)`),
		suggestion: "Align execution mode: keep interactive clarification only in planning/spec skills, and enforce zero-interruption during fix rounds.",
	},
	{
		code:       ConflictTestMutation,
		severity:   SeverityHigh,
		title:      "Protected test immutability conflicts with test modification instruction",
		sideAName:  "forbid-test-edit",
		sideARegex: regexp.MustCompile(`(?i)(严禁修改.*测试|严禁修改.*_test|never modify test|do not modify.*test)`),
		sideBName:  "allow-test-edit",
		sideBRegex: regexp.MustCompile(`(?i)(update failing tests|modify the tests|fix the test assertions|修改测试断言|更新测试用例)`),
		suggestion: "Separate Stage 1 (test generation) from Stage 2 (code fix) so test-editing skills cannot fire during fix loops.",
	},
	{
		code:       ConflictGitAutoCommit,
		severity:   SeverityMedium,
		title:      "No-auto-commit/push rule conflicts with automatic git commit/push instruction",
		sideAName:  "forbid-git-write",
		sideARegex: regexp.MustCompile(`(?i)(禁止自动提交|never commit|do not commit|never push|do not push)`),
		sideBName:  "auto-git-write",
		sideBRegex: regexp.MustCompile(`(?i)(always commit and push|auto-commit after|git push origin)`),
		suggestion: "Let looper's sandbox manager handle checkpoints/merges instead of letting skills commit or push directly.",
	},
	{
		code:       ConflictDependencyScope,
		severity:   SeverityMedium,
		title:      "No-new-dependency constraint conflicts with package installation instruction",
		sideAName:  "forbid-deps",
		sideARegex: regexp.MustCompile(`(?i)(禁止.*引入.*依赖|禁止.*第三方库|no new dependencies|do not add dependencies)`),
		sideBName:  "install-deps",
		sideBRegex: regexp.MustCompile(`(?i)(run npm install|run pip install|run go get|cargo add|安装新依赖)`),
		suggestion: "Clarify in SPEC.md whether third-party dependencies are allowed for this task.",
	},
}

// Run scans AGENTS.md, SKILL.md, SPEC.md, and config.yaml for prompt & command conflicts.
func Run(rootDir string, opts Options) (*Report, error) {
	docs, scanned := collectDocs(rootDir, opts)
	rep := &Report{
		ScannedFiles: scanned,
		Findings:     []Finding{},
	}

	// 1. Cross-document & intra-document rule hedging checks.
	sideAMatched := make(map[ConflictCode]bool, len(conflictPairs))
	for _, pair := range conflictPairs {
		var sideAFiles, sideBFiles []string
		for _, d := range docs {
			if pair.sideARegex.MatchString(d.content) {
				sideAFiles = append(sideAFiles, d.path)
			}
			if pair.sideBRegex.MatchString(d.content) {
				sideBFiles = append(sideBFiles, d.path)
			}
		}
		if len(sideAFiles) > 0 {
			sideAMatched[pair.code] = true
		}
		if len(sideAFiles) > 0 && len(sideBFiles) > 0 {
			sources := dedupStrings(append(sideAFiles, sideBFiles...))
			rep.Findings = append(rep.Findings, Finding{
				Code:       pair.code,
				Severity:   pair.severity,
				Title:      pair.title,
				Sources:    sources,
				Detail:     fmt.Sprintf("%s matched in %v; %s matched in %v", pair.sideAName, sideAFiles, pair.sideBName, sideBFiles),
				Suggestion: pair.suggestion,
			})
		}
	}

	// 2. Config vs Prompt/Language consistency checks.
	if cfg, err := config.Load(rootDir); err == nil {
		rep.ScannedFiles = append(rep.ScannedFiles, filepath.Join(".loop", "config.yaml"))
		rep.Findings = append(rep.Findings, auditConfig(cfg, sideAMatched[ConflictInteraction])...)
	}

	for _, f := range rep.Findings {
		if f.Severity == SeverityHigh {
			rep.HasHighRisk = true
			break
		}
	}
	return rep, nil
}

func auditConfig(cfg *config.Config, wantsZeroInterrupt bool) []Finding {
	var findings []Finding

	if wantsZeroInterrupt && cfg.Agents.Default != "" {
		if cmdArgs, ok := cfg.Agents.Commands[cfg.Agents.Default]; ok {
			if !hasAutoApproveFlag(cmdArgs) {
				findings = append(findings, Finding{
					Code:       ConflictCmdInteractive,
					Severity:   SeverityHigh,
					Title:      "Zero-interruption policy conflicts with interactive Agent CLI command",
					Sources:    []string{".loop/config.yaml"},
					Detail:     fmt.Sprintf("agents.commands[%q] (%q) has no non-interactive approval flag", cfg.Agents.Default, strings.Join(cmdArgs, " ")),
					Suggestion: "Add --full-auto (codex), -y (gemini), or --permission-mode acceptEdits (claude) to agents.commands.",
				})
			}
		}
	}

	// Check if test_cmd language mismatches protected_regex using shared LanguageSpec.
	if spec, ok := config.MatchLanguageByTestCmd(cfg.Gates.TestCmd); ok {
		joinedRegex := strings.Join(cfg.Gates.ProtectedRegex, " ")
		covered := false
		for _, ext := range spec.TestFileExtensions {
			if strings.Contains(joinedRegex, ext) {
				covered = true
				break
			}
		}
		if !covered {
			findings = append(findings, Finding{
				Code:       ConflictProtectedMismatch,
				Severity:   SeverityMedium,
				Title:      fmt.Sprintf("%s test_cmd is not covered by gates.protected_regex", spec.Name),
				Sources:    []string{".loop/config.yaml"},
				Detail:     fmt.Sprintf("test_cmd=%q but protected_regex=%v does not match %s tests", cfg.Gates.TestCmd, cfg.Gates.ProtectedRegex, spec.Name),
				Suggestion: fmt.Sprintf("Add %s to gates.protected_regex.", strings.Join(spec.ProtectedRegex, ", ")),
			})
		}
	}

	return findings
}

func hasAutoApproveFlag(cmdArgs []string) bool {
	for i, arg := range cmdArgs {
		switch arg {
		case "-y", "--yolo", "--full-auto", "--yes-always":
			return true
		case "--permission-mode", "--allowedTools":
			if i+1 < len(cmdArgs) && strings.TrimSpace(cmdArgs[i+1]) != "" {
				return true
			}
		default:
			if strings.HasPrefix(arg, "--permission-mode=") && len(arg) > len("--permission-mode=") {
				return true
			}
			if strings.HasPrefix(arg, "--allowedTools=") && len(arg) > len("--allowedTools=") {
				return true
			}
		}
	}
	return false
}

func collectDocs(rootDir string, opts Options) ([]doc, []string) {
	var candidates []string
	candidates = append(candidates, config.ResolveAgentsFiles(rootDir)...)
	candidates = append(candidates, opts.ExtraAgents...)

	specPath := filepath.Join(rootDir, config.LoopDirName, "SPEC.md")
	if info, err := os.Stat(specPath); err == nil && !info.IsDir() {
		candidates = append(candidates, specPath)
	}

	// Auto-discover SKILL.md under common agent skill directories.
	skillRoots := []string{
		filepath.Join(rootDir, ".claude", "skills"),
		filepath.Join(rootDir, ".codex", "skills"),
		filepath.Join(rootDir, ".gemini", "skills"),
		filepath.Join(rootDir, ".agents", "skills"),
	}
	skillRoots = append(skillRoots, opts.ExtraSkills...)

	for _, sr := range skillRoots {
		info, err := os.Stat(sr)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			candidates = append(candidates, sr)
			continue
		}
		_ = filepath.Walk(sr, func(path string, fi os.FileInfo, err error) error {
			if err != nil || fi.IsDir() {
				return nil
			}
			if strings.EqualFold(fi.Name(), "SKILL.md") {
				candidates = append(candidates, path)
			}
			return nil
		})
	}

	candidates = dedupStrings(candidates)
	var docs []doc
	var scanned []string
	for _, p := range candidates {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(rootDir, p)
		if err != nil || strings.HasPrefix(rel, "..") {
			rel = p
		}
		rel = filepath.ToSlash(rel)
		docs = append(docs, doc{path: rel, content: string(raw)})
		scanned = append(scanned, rel)
	}
	return docs, scanned
}

func dedupStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
