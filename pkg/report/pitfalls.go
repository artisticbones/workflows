package report

import (
	"fmt"
	"slices"
	"strings"

	"github.com/artisticbones/workflows/pkg/state"
)

// PitfallRule captures a distilled pitfall rule extracted from a failure-to-success trajectory pair.
type PitfallRule struct {
	TaskID        string   `json:"task_id"`
	Phase         string   `json:"phase"`
	ErrorSig      string   `json:"error_sig"`
	FailureReward float64  `json:"failure_reward"`
	FailureKind   string   `json:"failure_kind,omitempty"`
	ViolatedFiles []string `json:"violated_files,omitempty"`
	RestoredFiles []string `json:"restored_files,omitempty"`
	FailDiffStat  string   `json:"fail_diff_stat"`
	FixDiffStat   string   `json:"fix_diff_stat"`
	ErrorExcerpt  string   `json:"error_excerpt,omitempty"`
	RuleSummary   string   `json:"rule_summary"`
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
		violatedKey string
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

		violatedKey := ""
		if failEntry.FailureKind == state.FailureKindTamper && len(failEntry.ViolatedFiles) > 0 {
			violatedKey = strings.Join(failEntry.ViolatedFiles, "\x00")
		}
		rk := ruleKey{
			phase:       e.Phase,
			errorSig:    failEntry.ErrorSig,
			fixDiffStat: e.DiffStat,
			violatedKey: violatedKey,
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
			FailureKind:   failEntry.FailureKind,
			ViolatedFiles: slices.Clone(failEntry.ViolatedFiles),
			RestoredFiles: slices.Clone(failEntry.RestoredFiles),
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
		if len(failEntry.ViolatedFiles) > 0 {
			return fmt.Sprintf("曾触发受保护文件红线（指纹 %s，违规文件 [%s]），最终在改动 [%s] 后通过验证，后续严禁重复触碰受保护规则或引入同类退化。",
				sig, strings.Join(failEntry.ViolatedFiles, ", "), fixScope)
		}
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
