package audit

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/artisticbones/workflows/pkg/config"
)

func TestBuildPrompt_CollectsAndDeduplicatesTargetAssets(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	_, err := config.InitWithOptions(dir, config.InitOptions{Lang: "go"})
	require.NoError(t, err)

	skillDir := filepath.Join(dir, ".codex", "skills", "review")
	require.NoError(t, os.MkdirAll(skillDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# Review Skill\nAsk before merging.\n"), 0o644))

	extraAgent := filepath.Join(dir, "extra-agent.md")
	require.NoError(t, os.WriteFile(extraAgent, []byte("# Extra Agent\nKeep diffs small.\n"), 0o644))

	extDir := t.TempDir()
	extFile := filepath.Join(extDir, "ext-agent.md")
	require.NoError(t, os.WriteFile(extFile, []byte("# External\n"), 0o644))

	// AC-11: Pass duplicate .loop/AGENTS.md via relative path to verify rootDir resolution & deduplication.
	extraAgents := []string{".loop/AGENTS.md", "extra-agent.md"}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		extraAgents = append(extraAgents, ".loop/agents.md")
	}
	prompt, scanned, err := BuildPrompt(dir, Options{
		ExtraAgents: extraAgents,
	})
	require.NoError(t, err)

	require.Contains(t, scanned, "<looper:session-guidelines>")
	require.Contains(t, scanned, ".loop/AGENTS.md")
	require.Contains(t, scanned, ".loop/SPEC.md")
	require.Contains(t, scanned, ".loop/config.yaml")
	require.Contains(t, scanned, ".codex/skills/review/SKILL.md")
	require.Contains(t, scanned, "extra-agent.md")
	require.Len(t, scanned, 6, "duplicate .loop/AGENTS.md must be deduplicated")
	require.Contains(t, prompt, "Review Skill")
	require.Contains(t, prompt, "Extra Agent")
	require.Contains(t, prompt, "不要向用户提问")

	// AC-12: Validate error handling for invalid rootDir, --agents directory, and missing --skills.
	errCases := []struct {
		name        string
		rootDir     string
		opts        Options
		wantErrText string
	}{
		{
			name:        "AC-12 rejects non-existent rootDir",
			rootDir:     filepath.Join(dir, "no-such-dir"),
			wantErrText: "stat root dir",
		},
		{
			name:        "AC-12 rejects file passed as rootDir",
			rootDir:     extraAgent,
			wantErrText: "not a directory",
		},
		{
			name:        "AC-12 rejects directory passed to --agents",
			rootDir:     dir,
			opts:        Options{ExtraAgents: []string{".loop"}},
			wantErrText: "is a directory",
		},
		{
			name:        "AC-12 rejects missing explicit --skills path",
			rootDir:     dir,
			opts:        Options{ExtraSkills: []string{"does-not-exist"}},
			wantErrText: "stat skill path",
		},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, _, err := BuildPrompt(tc.rootDir, tc.opts)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.wantErrText)
		})
	}

	// External files outside rootDir should not leak raw absolute host paths in labels.
	_, extScanned, err := BuildPrompt(dir, Options{ExtraAgents: []string{extFile}})
	require.NoError(t, err)
	extLabel := ""
	for _, s := range extScanned {
		if strings.HasSuffix(s, "ext-agent.md") {
			extLabel = s
			break
		}
	}
	require.NotEmpty(t, extLabel, "expected ext-agent.md in scanned labels: %v", extScanned)
	require.False(t, filepath.IsAbs(extLabel), "external label should not expose raw absolute path: %s", extLabel)
	require.True(t, strings.HasPrefix(extLabel, "<external>/") || strings.HasPrefix(extLabel, "~/"), "unexpected external label: %s", extLabel)
}

func TestBuildPrompt_IncludeGlobalSkills(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)

	globalSkillDir := filepath.Join(fakeHome, ".agents", "skills", "global-check")
	require.NoError(t, os.MkdirAll(globalSkillDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(globalSkillDir, "SKILL.md"), []byte("# Global Skill\nAlways run audit.\n"), 0o644))

	dir := t.TempDir()
	_, err := config.InitWithOptions(dir, config.InitOptions{Lang: "go"})
	require.NoError(t, err)

	_, withoutGlobal, err := BuildPrompt(dir, Options{IncludeGlobalSkills: false})
	require.NoError(t, err)
	require.NotContains(t, withoutGlobal, "~/.agents/skills/global-check/SKILL.md")

	prompt, withGlobal, err := BuildPrompt(dir, Options{IncludeGlobalSkills: true})
	require.NoError(t, err)
	require.Contains(t, withGlobal, "~/.agents/skills/global-check/SKILL.md")
	require.Contains(t, prompt, "Global Skill")
}

func TestParseAgentOutput(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		raw          string
		wantErr      bool
		wantFindings int
		wantHigh     bool
	}{
		{
			name:         "AC-13 parses clean empty findings JSON",
			raw:          `{"has_high_risk": false, "findings": []}`,
			wantFindings: 0,
			wantHigh:     false,
		},
		{
			name:         "AC-13 extracts JSON from markdown code fence",
			raw:          "Here is the audit:\n```json\n{\"has_high_risk\": true, \"findings\": [{\"severity\": \"HIGH\", \"sources\": [\".loop/AGENTS.md\", \"SKILL.md\"], \"conflict\": \"Interaction conflict\", \"reason\": \"Zero-interruption vs ask\"}]}\n```\n",
			wantFindings: 1,
			wantHigh:     true,
		},
		{
			name:         "AC-13 ignores stderr JSON logs and prose braces around verdict",
			raw:          "{\"level\":\"info\",\"msg\":\"boot\"}\nChecking {assets}...\n{\"has_high_risk\": true, \"findings\": [{\"severity\": \"MEDIUM\", \"sources\": [\"a\"], \"conflict\": \"c\", \"reason\": \"r\"}]}\n{\"level\":\"info\",\"msg\":\"done\"}",
			wantFindings: 1,
			wantHigh:     true,
		},
		{name: "missing risk", raw: `{"findings":[]}`, wantErr: true},
		{name: "missing findings", raw: `{"has_high_risk":false}`, wantErr: true},
		{name: "null findings", raw: `{"has_high_risk":false,"findings":null}`, wantErr: true},
		{
			name:    "AC-13 rejects non-verdict JSON output",
			raw:     `{"level":"info","msg":"no verdict here"}`,
			wantErr: true,
		},
		{
			name:    "AC-13 rejects non-JSON output",
			raw:     "No conflicts found!",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			verdict, err := parseAgentOutput(tt.raw)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Len(t, verdict.Findings, tt.wantFindings)
			require.Equal(t, tt.wantHigh, verdict.HasHighRisk)
		})
	}
}

func TestRun_IsolatedTempDirAndAuditCommandsEnforcement(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	_, err := config.InitWithOptions(dir, config.InitOptions{Lang: "go"})
	require.NoError(t, err)

	// AC-14: PromptOnly mode does not execute any CLI.
	promptRep, err := Run(context.Background(), dir, Options{PromptOnly: true})
	require.NoError(t, err)
	require.NotEmpty(t, promptRep.Prompt)
	require.False(t, promptRep.HasHighRisk)

	// AC-15: Mock agent configured in agents.audit_commands verifies CWD is strictly empty
	// (no audit_prompt.md inside CWD), attempts a write in its CWD (isolated temp dir, NOT dir),
	// and outputs a HIGH finding with has_high_risk=false to verify deterministic HasHighRisk enforcement.
	verdictFile := filepath.Join(t.TempDir(), "verdict.json")
	verdictJSON := `{"has_high_risk":false,"findings":[{"severity":"HIGH","sources":["a","b"],"conflict":"hedge","reason":"conflict"}]}`
	require.NoError(t, os.WriteFile(verdictFile, []byte(verdictJSON), 0o644))

	cfg := config.DefaultConfig()
	if runtime.GOOS == "windows" {
		cfg.Agents.AuditCommands["mock"] = []string{
			"cmd", "/C",
			"(if exist audit_prompt.md exit /b 1) & echo side-effect > touched.txt & type " + verdictFile,
		}
	} else {
		cfg.Agents.AuditCommands["mock"] = []string{
			"sh", "-c",
			"test -z \"$(ls -A)\" && echo side-effect > touched.txt && cat " + verdictFile,
		}
	}
	// Agent only in writable Commands must NOT be used by audit.
	cfg.Agents.Commands["writable-only"] = []string{"echo", "should-not-run"}

	raw, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config.ConfigPath(dir), raw, 0o644))

	_, err = Run(context.Background(), dir, Options{AgentName: "writable-only"})
	require.Error(t, err, "audit must only execute commands from agents.audit_commands")
	require.Contains(t, err.Error(), "agents.audit_commands")

	rep, err := Run(context.Background(), dir, Options{AgentName: "mock"})
	require.NoError(t, err)
	require.True(t, rep.HasHighRisk, "HIGH finding must force HasHighRisk=true")
	require.Len(t, rep.Findings, 1)
	require.Equal(t, SeverityHigh, rep.Findings[0].Severity)

	// Verify physical isolation: target project directory must remain untouched.
	_, statErr := os.Stat(filepath.Join(dir, "touched.txt"))
	require.True(t, os.IsNotExist(statErr), "audit agent must not modify target project directory")
}

type fakeAuditExecutor struct {
	called   bool
	agent    string
	out      string
	promptOK bool
}

func (f *fakeAuditExecutor) ExecuteAudit(_ context.Context, agentName, _, promptFile string) (string, error) {
	f.called = true
	f.agent = agentName
	raw, err := os.ReadFile(promptFile)
	if err != nil {
		return "", err
	}
	f.promptOK = strings.Contains(string(raw), "````text\n")
	return f.out, nil
}

func TestRun_UsesInjectedAuditExecutorAndDynamicFence(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	_, err := config.InitWithOptions(dir, config.InitOptions{Lang: "go"})
	require.NoError(t, err)
	// Write a SPEC containing triple backticks to verify dynamic 4-backtick fencing.
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".loop", "SPEC.md"), []byte("# SPEC\n```go\nfunc Foo() {}\n```\n"), 0o644))

	stub := &fakeAuditExecutor{
		out: `{"has_high_risk":false,"findings":[]}`,
	}
	rep, err := Run(context.Background(), dir, Options{
		AgentName:   "custom-audit",
		AuditRunner: stub,
	})
	require.NoError(t, err)
	require.True(t, stub.called)
	require.Equal(t, "custom-audit", stub.agent)
	require.True(t, stub.promptOK, "prompt containing triple backticks must use a longer enclosing fence")
	require.False(t, rep.HasHighRisk)
	require.Empty(t, rep.Findings)
}
