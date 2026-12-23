package report

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/state"
)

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
	if isBreakerTripped(rep.Breaker) {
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
	if len(rep.Decisions) > 0 {
		sb.WriteString("> 注：以下仅客观呈现受阻功能、原因与历史代码关联，不输出任何建议方案，交由人工思考决策。\n\n")
		for i, d := range rep.Decisions {
			fmt.Fprintf(&sb, "### 决策项 %d：阶段 `%s`\n\n", i+1, d.Stage)
			fmt.Fprintf(&sb, "- **对应功能**：%s\n", d.Feature)
			fmt.Fprintf(&sb, "- **问题原因**：%s\n", d.Reason)
			if d.LastDecision != "" {
				fmt.Fprintf(&sb, "- **最后一轮决策**：`%s`\n", d.LastDecision)
			}
			if d.FailureKind != "" {
				fmt.Fprintf(&sb, "- **失败类型**：`%s`\n", d.FailureKind)
			}
			if d.BreakerState != nil && (d.BreakerState.Status != "" || d.BreakerState.Tripped || d.BreakerState.Reason != "") {
				status := d.BreakerState.Status
				if status == "" && d.BreakerState.Tripped {
					status = state.BreakerStatusTripped
				}
				if d.BreakerState.Reason != "" {
					fmt.Fprintf(&sb, "- **熔断器状态**：`%s`（%s）\n", status, d.BreakerState.Reason)
				} else {
					fmt.Fprintf(&sb, "- **熔断器状态**：`%s`\n", status)
				}
			}
			if len(d.ViolatedFiles) > 0 {
				fmt.Fprintf(&sb, "- **受保护违规文件**：`%s`\n", strings.Join(d.ViolatedFiles, "`, `"))
			}
			if len(d.RestoredFiles) > 0 {
				fmt.Fprintf(&sb, "- **已自动还原文件**：`%s`\n", strings.Join(d.RestoredFiles, "`, `"))
			}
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
	} else if allStagesPassed(rep) {
		sb.WriteString("无需要人工干预的决策项，所有阶段均已通过。\n")
	} else if rep.TotalStages == 0 {
		sb.WriteString("未配置或未执行有效验证阶段（0 / 0），不能判定为所有阶段通过。\n")
	} else {
		sb.WriteString("存在未通过或未完成的阶段，尚无已记录的终态失败决策项。\n")
	}

	if len(rep.Pitfalls) > 0 {
		sb.WriteString("\n")
		sb.WriteString(RenderPitfallsMarkdown(rep.Pitfalls))
	}
	return sb.String()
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
		if len(r.ViolatedFiles) > 0 {
			fmt.Fprintf(&sb, "   - 违规文件：`%s`\n", strings.Join(r.ViolatedFiles, "`, `"))
		}
		if len(r.RestoredFiles) > 0 {
			fmt.Fprintf(&sb, "   - 已还原/清理文件：`%s`\n", strings.Join(r.RestoredFiles, "`, `"))
		}
		if r.FailDiffStat != "" || r.FixDiffStat != "" {
			fmt.Fprintf(&sb, "   - 改动对比：`%s` → `%s`\n", r.FailDiffStat, r.FixDiffStat)
		}
	}
	return sb.String()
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
