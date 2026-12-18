// Package report generates deterministic task completion and human-decision reports.
package report

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/sandbox"
	"github.com/artisticbones/workflows/pkg/state"
)

// StageSummary records the final outcome of one verification stage.
type StageSummary struct {
	Name           string            `json:"name"`
	Status         state.StageStatus `json:"status"`
	Rounds         int               `json:"rounds"`
	RollbackReason string            `json:"rollback_reason,omitempty"`
}

// HistoricalFileRef identifies a pre-existing file involved in a blocked stage.
type HistoricalFileRef struct {
	Path       string `json:"path"`
	LastCommit string `json:"last_commit,omitempty"`
}

// HumanDecisionItem captures factual context for a blocked/rolled-back stage requiring human decision.
// By design, it contains zero suggested solutions.
type HumanDecisionItem struct {
	Stage           string              `json:"stage"`
	Feature         string              `json:"feature"`
	Reason          string              `json:"reason"`
	InvolvesHistory bool                `json:"involves_history"`
	HistoricalFiles []HistoricalFileRef `json:"historical_files,omitempty"`
	NewFiles        []string            `json:"new_files,omitempty"`
	ErrorSummary    string              `json:"error_summary"`
}

// PitfallRule captures a distilled pitfall rule extracted from a failure-to-success trajectory pair.
type PitfallRule struct {
	TaskID        string  `json:"task_id"`
	Phase         string  `json:"phase"`
	ErrorSig      string  `json:"error_sig"`
	FailureReward float64 `json:"failure_reward"`
	FailDiffStat  string  `json:"fail_diff_stat"`
	FixDiffStat   string  `json:"fix_diff_stat"`
	ErrorExcerpt  string  `json:"error_excerpt,omitempty"`
	RuleSummary   string  `json:"rule_summary"`
}

// Report is the deterministic delivery summary written to .loop/state/<task>/REPORT.md.
type Report struct {
	TaskName       string              `json:"task_name"`
	CompletionRate int                 `json:"completion_rate"`
	PassedStages   int                 `json:"passed_stages"`
	TotalStages    int                 `json:"total_stages"`
	Stages         []StageSummary      `json:"stages"`
	Decisions      []HumanDecisionItem `json:"decisions"`
	Pitfalls       []PitfallRule       `json:"pitfalls,omitempty"`
	ReportFile     string              `json:"report_file"`
	Execution      *state.Execution    `json:"execution,omitempty"`
	Breaker        *state.BreakerState `json:"breaker_state,omitempty"`
	History        []state.RoundRecord `json:"history,omitempty"`
}

// Generate builds the deterministic report from evidence.json, .loop/SPEC.md, and Git history,
// and writes .loop/state/<task>/REPORT.md.
func Generate(ctx context.Context, workDir, taskName string, cfg *config.Config, sb *sandbox.GitManager) (*Report, error) {
	ev, err := state.Load(workDir, taskName)
	if err != nil {
		return nil, fmt.Errorf("load evidence for report: %w", err)
	}

	stages := cfg.Gates.EffectiveStages()
	specContext := extractSpecFeature(workDir)

	rep := &Report{
		TaskName:    taskName,
		Execution:   ev.Execution,
		TotalStages: len(stages),
		Stages:      make([]StageSummary, 0, len(stages)),
		Decisions:   make([]HumanDecisionItem, 0),
		ReportFile:  state.ReportPath(workDir, taskName),
	}
	rep.Breaker = ev.BreakerState
	rep.History = ev.History

	for _, sc := range stages {
		st, ok := ev.Stages[sc.Name]
		status := state.StagePending
		rounds := 0
		rollbackReason := ""
		if ok {
			status = st.Status
			rounds = st.Round
			rollbackReason = st.RollbackReason
		}
		if status == state.StagePassed {
			rep.PassedStages++
		}
		rep.Stages = append(rep.Stages, StageSummary{
			Name:           sc.Name,
			Status:         status,
			Rounds:         rounds,
			RollbackReason: rollbackReason,
		})

		if ok && status == state.StageRolledBack {
			item := HumanDecisionItem{
				Stage:        sc.Name,
				Feature:      buildFeatureLabel(specContext, st.LastErrorTail),
				Reason:       st.RollbackReason,
				ErrorSummary: state.TailLines(st.LastErrorTail, 20),
			}
			for _, f := range st.AllTouchedFiles {
				if sb != nil {
					if isHist, lastCommit := sb.FileHistory(ctx, workDir, ev.BaseCommit, f); isHist {
						item.InvolvesHistory = true
						item.HistoricalFiles = append(item.HistoricalFiles, HistoricalFileRef{
							Path:       f,
							LastCommit: lastCommit,
						})
						continue
					}
				}
				item.NewFiles = append(item.NewFiles, f)
			}
			rep.Decisions = append(rep.Decisions, item)
		}
	}

	if rep.TotalStages > 0 {
		rep.CompletionRate = (rep.PassedStages * 100) / rep.TotalStages
	}

	entries, trajErr := state.LoadTrajectory(workDir, taskName)
	if trajErr != nil {
		return nil, fmt.Errorf("load trajectory for report: %w", trajErr)
	}
	rep.Pitfalls = DistillPitfalls(entries)

	md := RenderMarkdown(rep)
	if err := os.MkdirAll(filepath.Dir(rep.ReportFile), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir report dir: %w", err)
	}
	if err := os.WriteFile(rep.ReportFile, []byte(md), 0o644); err != nil {
		return nil, fmt.Errorf("write report %s: %w", rep.ReportFile, err)
	}
	snapshot := *rep
	snapshot.ReportFile = filepath.Base(rep.ReportFile)
	if err := state.SaveJSON(filepath.Join(filepath.Dir(rep.ReportFile), "report.json"), &snapshot); err != nil {
		return nil, fmt.Errorf("save structured report: %w", err)
	}
	return rep, nil
}

// LoadArchive returns a historical report without re-evaluating the project's current gates.
func LoadArchive(dir string) (*Report, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "report.json"))
	if os.IsNotExist(err) {
		return nil, fmt.Errorf("latest run has no generated report (evidence in %s)", dir)
	}
	if err != nil {
		return nil, fmt.Errorf("load archived report in %s: %w", dir, err)
	}
	var rep Report
	if err := json.Unmarshal(raw, &rep); err != nil {
		return nil, fmt.Errorf("decode archived report in %s: %w", dir, err)
	}
	rep.ReportFile = filepath.Join(dir, "REPORT.md")
	return &rep, nil
}

// RenderMarkdown formats Report as Markdown strictly presenting facts without suggested solutions.
func RenderMarkdown(rep *Report) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# 任务交付报告 (%s)\n\n", rep.TaskName)
	fmt.Fprintf(&sb, "## 1. 完成情况\n\n")
	if run := rep.Execution; run != nil {
		fmt.Fprintf(&sb, "- 节点状态为 `%s`，调用 Agent %d 次，最终变更 %d 个文件。\n", run.Status, run.Attempts, len(run.ChangedFiles))
		if run.FailurePhase != "" {
			fmt.Fprintf(&sb, "- 执行在 `%s` 阶段中止。\n", run.FailurePhase)
		}
		if len(run.ChangedFiles) > 0 {
			fmt.Fprintf(&sb, "- 变更文件为 `%s`。\n", strings.Join(run.ChangedFiles, "`、`"))
		}
		for _, round := range rep.History {
			if round.FailureKind != "" {
				fmt.Fprintf(&sb, "- 第 %d 轮门禁失败，原因为 `%s`。", round.Round, round.FailureKind)
				if len(round.ViolatedFiles) > 0 {
					fmt.Fprintf(&sb, "涉及受保护文件 `%s`。", strings.Join(round.ViolatedFiles, "`、`"))
				}
				sb.WriteString("\n")
			}
		}
	}
	if rep.Breaker != nil && rep.Breaker.Tripped {
		fmt.Fprintf(&sb, "- 已触发熔断。%s\n", rep.Breaker.Reason)
	}
	fmt.Fprintf(&sb, "- **总体完成度**：%d%%（%d / %d 阶段通过）\n\n", rep.CompletionRate, rep.PassedStages, rep.TotalStages)
	sb.WriteString("| 阶段 | 状态 | 耗时轮次 | 撤销/阻塞原因 |\n")
	sb.WriteString("| :--- | :--- | :--- | :--- |\n")
	for _, st := range rep.Stages {
		reason := st.RollbackReason
		if reason == "" {
			reason = "-"
		}
		fmt.Fprintf(&sb, "| `%s` | `%s` | %d | %s |\n", st.Name, st.Status, st.Rounds, reason)
	}

	sb.WriteString("\n## 2. 需要人工干预的决策项\n\n")
	if len(rep.Decisions) == 0 && rep.PassedStages != rep.TotalStages {
		sb.WriteString("存在未通过的阶段，尚无已回滚阶段的决策记录。\n")
	} else if len(rep.Decisions) == 0 {
		sb.WriteString("无需要人工干预的决策项，所有阶段均已通过。\n")
	} else {
		sb.WriteString("> 注：以下仅客观呈现受阻功能、原因与历史代码关联，不输出任何建议方案，交由人工思考决策。\n\n")
		for i, d := range rep.Decisions {
			fmt.Fprintf(&sb, "### 决策项 %d：阶段 `%s`\n\n", i+1, d.Stage)
			fmt.Fprintf(&sb, "- **对应功能**：%s\n", d.Feature)
			fmt.Fprintf(&sb, "- **问题原因**：%s\n", d.Reason)
			if d.InvolvesHistory {
				sb.WriteString("- **是否涉及历史原因**：是（涉及任务前已存在的历史文件）\n")
				for _, hf := range d.HistoricalFiles {
					if hf.LastCommit != "" {
						fmt.Fprintf(&sb, "  - `%s`（最近历史提交：`%s`）\n", hf.Path, hf.LastCommit)
					} else {
						fmt.Fprintf(&sb, "  - `%s`\n", hf.Path)
					}
				}
			} else {
				sb.WriteString("- **是否涉及历史原因**：否（仅涉及本次新增文件或无历史文件改动）\n")
			}
			if len(d.NewFiles) > 0 {
				fmt.Fprintf(&sb, "- **涉及新增文件**：`%s`\n", strings.Join(d.NewFiles, "`, `"))
			}
			if strings.TrimSpace(d.ErrorSummary) != "" {
				sb.WriteString("- **失败现场摘要**：\n```text\n")
				sb.WriteString(d.ErrorSummary)
				sb.WriteString("\n```\n")
			}
			sb.WriteString("\n")
		}
	}

	if len(rep.Pitfalls) > 0 {
		sb.WriteString("\n")
		sb.WriteString(RenderPitfallsMarkdown(rep.Pitfalls))
	}
	return sb.String()
}

// DistillPitfalls extracts deduplicated pitfall rules from contrastive (failure -> success)
// trajectory pairs within the same task and phase.
func DistillPitfalls(entries []state.TrajectoryEntry) []PitfallRule {
	type phaseKey struct {
		taskID string
		phase  string
	}
	type ruleKey struct {
		phase       string
		errorSig    string
		fixDiffStat string
	}

	pendingFailure := make(map[phaseKey]state.TrajectoryEntry)
	seenRules := make(map[ruleKey]struct{})
	var rules []PitfallRule

	for _, e := range entries {
		pk := phaseKey{taskID: e.TaskID, phase: e.Phase}
		if e.Reward <= state.RewardFail {
			pendingFailure[pk] = e
			continue
		}
		if e.Reward < state.RewardPass {
			continue
		}
		failEntry, ok := pendingFailure[pk]
		if !ok {
			continue
		}
		delete(pendingFailure, pk)

		rk := ruleKey{
			phase:       e.Phase,
			errorSig:    failEntry.ErrorSig,
			fixDiffStat: e.DiffStat,
		}
		if _, dup := seenRules[rk]; dup {
			continue
		}
		seenRules[rk] = struct{}{}

		excerpt := firstNonEmptyLine(failEntry.ErrorTail)
		rules = append(rules, PitfallRule{
			TaskID:        e.TaskID,
			Phase:         e.Phase,
			ErrorSig:      failEntry.ErrorSig,
			FailureReward: failEntry.Reward,
			FailDiffStat:  failEntry.DiffStat,
			FixDiffStat:   e.DiffStat,
			ErrorExcerpt:  excerpt,
			RuleSummary:   formatPitfallSummary(failEntry, e),
		})
	}
	return rules
}

// DistillTaskPitfalls loads trajectory.jsonl for taskID and returns distilled rules with their Markdown summary.
func DistillTaskPitfalls(workDir, taskID string) ([]PitfallRule, string, error) {
	entries, err := state.LoadTrajectory(workDir, taskID)
	if err != nil {
		return nil, "", err
	}
	rules := DistillPitfalls(entries)
	return rules, RenderPitfallsMarkdown(rules), nil
}

// RenderPitfallsMarkdown formats distilled failure-to-success pitfall rules as Markdown.
func RenderPitfallsMarkdown(rules []PitfallRule) string {
	var sb strings.Builder
	sb.WriteString("## 3. 防坑规则摘要（失败→成功对比蒸馏）\n\n")
	if len(rules) == 0 {
		sb.WriteString("暂无可蒸馏的失败→成功轨迹对。\n")
		return sb.String()
	}
	for i, r := range rules {
		fmt.Fprintf(&sb, "%d. **阶段 `%s`**（失败奖励 `%.1f` → 通过 `1.0`，错误指纹 `%s`）：%s\n",
			i+1, r.Phase, r.FailureReward, r.ErrorSig, r.RuleSummary)
		if r.ErrorExcerpt != "" {
			fmt.Fprintf(&sb, "   - 失败特征：`%s`\n", r.ErrorExcerpt)
		}
		if r.FailDiffStat != "" || r.FixDiffStat != "" {
			fmt.Fprintf(&sb, "   - 改动对比：`%s` → `%s`\n", r.FailDiffStat, r.FixDiffStat)
		}
	}
	return sb.String()
}

func formatPitfallSummary(failEntry, passEntry state.TrajectoryEntry) string {
	sig := failEntry.ErrorSig
	if sig == "" {
		sig = "unknown"
	}
	fixScope := passEntry.DiffStat
	if fixScope == "" {
		fixScope = "0 files changed"
	}
	if failEntry.Reward <= state.RewardPenalty {
		return fmt.Sprintf("曾触发高危门禁红线/回滚（指纹 %s），最终在改动 [%s] 后通过验证，后续严禁重复触碰受保护规则或引入同类退化。", sig, fixScope)
	}
	return fmt.Sprintf("曾出现门禁失败（指纹 %s），最终通过改动 [%s] 修复并通过验证，修改相关模块时应优先覆盖该边界。", sig, fixScope)
}

func firstNonEmptyLine(s string) string {
	for _, line := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func extractSpecFeature(workDir string) string {
	raw, err := os.ReadFile(filepath.Join(workDir, config.LoopDirName, "SPEC.md"))
	if err != nil {
		return "未提供 .loop/SPEC.md"
	}
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "# ") {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, "# "))
		}
	}
	return ".loop/SPEC.md"
}

var failedTestNameRe = regexp.MustCompile(`--- FAIL:\s+(\S+)`)

func buildFeatureLabel(specTitle, errorTail string) string {
	matches := failedTestNameRe.FindAllStringSubmatch(errorTail, 3)
	if len(matches) == 0 {
		return specTitle
	}
	names := make([]string, 0, len(matches))
	for _, m := range matches {
		names = append(names, m[1])
	}
	return fmt.Sprintf("%s（失败用例：%s）", specTitle, strings.Join(names, ", "))
}
