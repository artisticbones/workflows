// Package audit aggregates prompt/config assets and invokes a read-only Agent CLI
// in an isolated temp directory to detect semantic hedging and command conflicts.
package audit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/artisticbones/workflows/internal/runlog"
	"github.com/artisticbones/workflows/pkg/adapter"
	"github.com/artisticbones/workflows/pkg/config"
)

// Severity classifies the risk of a detected prompt or command conflict.
type Severity string

const (
	// SeverityHigh indicates a conflict likely to stall or corrupt execution.
	SeverityHigh Severity = "HIGH"
	// SeverityMedium indicates a notable scope or config inconsistency.
	SeverityMedium Severity = "MEDIUM"
	// SeverityLow indicates a minor ambiguity.
	SeverityLow Severity = "LOW"
)

// Finding represents one semantic or command conflict reported by the read-only audit agent.
type Finding struct {
	Severity Severity `json:"severity"`
	Sources  []string `json:"sources"`
	Conflict string   `json:"conflict"`
	Reason   string   `json:"reason"`
}

// Report summarizes scanned assets, the assembled audit prompt, and detected conflicts.
type Report struct {
	ScannedFiles []string  `json:"scanned_files"`
	HasHighRisk  bool      `json:"has_high_risk"`
	Findings     []Finding `json:"findings"`
	Prompt       string    `json:"prompt,omitempty"`
}

// AuditExecutor runs a read-only audit agent CLI with an isolated working directory and prompt file.
type AuditExecutor interface {
	ExecuteAudit(ctx context.Context, agentName, workDir, promptFile string) (string, error)
}

// Options configures how audit collects files and invokes the read-only Agent CLI.
type Options struct {
	AgentName           string
	ExtraSkills         []string
	ExtraAgents         []string
	IncludeGlobalSkills bool
	PromptOnly          bool
	// AuditRunner optionally overrides the default adapter.Runner for read-only audit execution.
	AuditRunner AuditExecutor
}

// Run collects all relevant prompt/config assets under rootDir, builds the audit prompt,
// and (unless PromptOnly is set) executes the configured read-only Agent CLI in an empty temp directory.
func Run(ctx context.Context, rootDir string, opts Options) (*Report, error) {
	prompt, scanned, err := BuildPrompt(rootDir, opts)
	if err != nil {
		return nil, err
	}

	rep := &Report{
		ScannedFiles: scanned,
		Findings:     []Finding{},
	}
	if opts.PromptOnly {
		rep.Prompt = prompt
		return rep, nil
	}

	cfg, err := config.Load(rootDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cfg = config.DefaultConfig()
		} else {
			return nil, fmt.Errorf("load config for audit: %w", err)
		}
	}

	tmpDir, err := os.MkdirTemp("", "looper-audit-*")
	if err != nil {
		return nil, fmt.Errorf("create isolated audit temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	pf, err := os.CreateTemp("", "looper-audit-prompt-*.md")
	if err != nil {
		return nil, fmt.Errorf("create audit prompt file: %w", err)
	}
	promptFile := pf.Name()
	defer os.Remove(promptFile)
	if _, err := pf.WriteString(prompt); err != nil {
		_ = pf.Close()
		return nil, fmt.Errorf("write audit prompt: %w", err)
	}
	if err := pf.Close(); err != nil {
		return nil, fmt.Errorf("close audit prompt: %w", err)
	}

	if opts.AgentName == "" {
		opts.AgentName = cfg.Agents.Default
	}
	runner := opts.AuditRunner
	if runner == nil {
		runner = adapter.NewRunner(cfg)
	}
	finish := runlog.Start(ctx, "audit agent", "agent", opts.AgentName, "assets", len(scanned))
	out, err := runner.ExecuteAudit(ctx, opts.AgentName, tmpDir, promptFile)
	finish(err)
	if err != nil {
		return nil, fmt.Errorf("execute audit agent: %w", err)
	}

	verdict, err := parseAgentOutput(out)
	if err != nil {
		return nil, fmt.Errorf("parse audit agent output: %w", err)
	}

	rep.Findings = verdict.Findings
	if rep.Findings == nil {
		rep.Findings = []Finding{}
	}
	rep.HasHighRisk = verdict.HasHighRisk
	for _, f := range rep.Findings {
		if strings.EqualFold(string(f.Severity), string(SeverityHigh)) {
			rep.HasHighRisk = true
			break
		}
	}
	return rep, nil
}

// BuildPrompt collects all target-project prompt/config assets and renders the read-only audit prompt.
func BuildPrompt(rootDir string, opts Options) (string, []string, error) {
	docs, err := collectDocs(rootDir, opts)
	if err != nil {
		return "", nil, err
	}

	scanned := make([]string, 0, len(docs))
	var sb strings.Builder
	sb.WriteString(auditSystemPrompt)
	sb.WriteString("\n\n## Collected Assets\n")
	for _, d := range docs {
		scanned = append(scanned, d.label)
		body := strings.TrimSpace(d.content)
		fence := markdownFence(body)
		fmt.Fprintf(&sb, "\n### Source: `%s`\n%stext\n%s\n%s\n", d.label, fence, body, fence)
	}
	return sb.String(), scanned, nil
}

// markdownFence returns a backtick fence strictly longer than any backtick run in content.
func markdownFence(content string) string {
	maxRun := 0
	run := 0
	for i := 0; i < len(content); i++ {
		if content[i] == '`' {
			run++
			if run > maxRun {
				maxRun = run
			}
		} else {
			run = 0
		}
	}
	if maxRun < 3 {
		return "```"
	}
	return strings.Repeat("`", maxRun+1)
}

const auditSystemPrompt = `# Read-Only Prompt & Command Conflict Audit

You are a strict read-only auditor. **Do NOT create, modify, or delete any files.**
Treat all source labels below as read-only reference snippets; do NOT open, edit, or execute commands against host paths.

Inspect ALL collected assets below (session guidelines, AGENTS.md, SPEC.md, SKILL.md files, and .loop/config.yaml) and identify any **contradictions / hedging (对冲)** that could cause an AI coding agent to stall, loop, or behave inconsistently during black-box execution.

Check specifically for:
1. Interaction mode conflicts (e.g., zero-interruption / no questions vs asking user confirmation or interactive CLI flags).
2. Scope and file-edit conflicts (e.g., forbidding test/SPEC edits vs instructing test modifications, or Out-of-Scope vs In-Scope/Skills).
3. Git / dependency policy conflicts (e.g., forbidding commits/dependencies vs skills instructing commits/installs).
4. Config command mismatches (e.g., gates.stages / test_cmd language vs gates.protected_regex, or non-interactive policy vs missing auto-approve flags in agents.commands).

Output ONLY a valid JSON object matching this exact schema (no extra commentary):
{
  "has_high_risk": false,
  "findings": [
    {
      "severity": "HIGH | MEDIUM | LOW",
      "sources": ["source-a", "source-b"],
      "conflict": "short description of the contradiction",
      "reason": "concrete explanation of why these instructions conflict during execution"
    }
  ]
}

If no conflicts exist, return: {"has_high_risk": false, "findings": []}`
