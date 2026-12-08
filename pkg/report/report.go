// Package report generates deterministic task completion and human-decision reports.
package report

import (
	"context"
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

// Report is the deterministic delivery summary written to .loop/state/<task>/REPORT.md.
type Report struct {
	TaskName       string              `json:"task_name"`
	CompletionRate int                 `json:"completion_rate"`
	PassedStages   int                 `json:"passed_stages"`
	TotalStages    int                 `json:"total_stages"`
	Stages         []StageSummary      `json:"stages"`
	Decisions      []HumanDecisionItem `json:"decisions"`
	ReportFile     string              `json:"report_file"`
}

// Generate builds the deterministic report from evidence.json, .loop/SPEC.md, and Git history,
// and writes .loop/state/<task>/REPORT.md.
func Generate(ctx context.Context, workDir, taskName string, cfg *config.Config, sb sandbox.Manager) (*Report, error) {
	ev, err := state.Load(workDir, taskName)
	if err != nil {
		return nil, fmt.Errorf("load evidence for report: %w", err)
	}

	stages := cfg.Gates.EffectiveStages()
	specContext := extractSpecFeature(workDir)

	rep := &Report{
		TaskName:    taskName,
		TotalStages: len(stages),
		Stages:      make([]StageSummary, 0, len(stages)),
		Decisions:   make([]HumanDecisionItem, 0),
		ReportFile:  state.ReportPath(workDir, taskName),
	}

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
				ErrorSummary: truncateLines(st.LastErrorTail, 20),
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

	md := RenderMarkdown(rep)
	if err := os.MkdirAll(filepath.Dir(rep.ReportFile), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir report dir: %w", err)
	}
	if err := os.WriteFile(rep.ReportFile, []byte(md), 0o644); err != nil {
		return nil, fmt.Errorf("write report %s: %w", rep.ReportFile, err)
	}
	return rep, nil
}

// RenderMarkdown formats Report as Markdown strictly presenting facts without suggested solutions.
func RenderMarkdown(rep *Report) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# 任务交付报告 (%s)\n\n", rep.TaskName)
	fmt.Fprintf(&sb, "## 1. 完成情况\n\n")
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
	if len(rep.Decisions) == 0 {
		sb.WriteString("无需要人工干预的决策项，所有阶段均已通过。\n")
		return sb.String()
	}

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

func truncateLines(s string, maxLines int) string {
	normalized := strings.ReplaceAll(strings.TrimSpace(s), "\r\n", "\n")
	if normalized == "" {
		return ""
	}
	lines := strings.Split(normalized, "\n")
	if len(lines) <= maxLines {
		return strings.Join(lines, "\n")
	}
	return strings.Join(lines[len(lines)-maxLines:], "\n")
}
