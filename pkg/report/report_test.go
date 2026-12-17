package report

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/artisticbones/workflows/pkg/audit"
	"github.com/artisticbones/workflows/pkg/config"
	"github.com/artisticbones/workflows/pkg/state"
)

func TestGenerate_WritesFactOnlyReportWithoutSuggestions(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loop"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".loop", "SPEC.md"), []byte("# SPEC: 订单并发扣减\n"), 0o644))

	cfg := config.DefaultConfig()
	cfg.Gates.Stages = []config.StageConfig{
		{Name: "unit", Cmd: "go test ./..."},
		{Name: "mock", Cmd: "go test -tags=mock ./...", ContinueOnFail: true},
		{Name: "smoke", Cmd: "go test -tags=smoke ./...", ContinueOnFail: true},
		{Name: "e2e", Cmd: "go test -tags=e2e ./..."},
	}

	ev := &state.Evidence{
		TaskName: "order-task",
		Stages: map[string]*state.StageState{
			"unit":  {Name: "unit", Status: state.StagePassed, Round: 1},
			"mock":  {Name: "mock", Status: state.StagePassed, Round: 1},
			"smoke": {Name: "smoke", Status: state.StagePassed, Round: 1},
			"e2e": {
				Name:            "e2e",
				Status:          state.StageRolledBack,
				Round:           2,
				RollbackReason:  "PATCH_LOOP_OSCILLATION",
				AllTouchedFiles: []string{"legacy/order.go"},
				LastErrorTail:   "--- FAIL: TestOrderE2E (0.12s)\nexpected 200 got 409",
			},
		},
	}
	require.NoError(t, state.Save(dir, "order-task", ev))

	rep, err := Generate(context.Background(), dir, "order-task", cfg, nil)
	require.NoError(t, err)
	require.Equal(t, 75, rep.CompletionRate)
	require.Equal(t, 3, rep.PassedStages)
	require.Equal(t, 4, rep.TotalStages)
	require.Len(t, rep.Decisions, 1)
	require.Contains(t, rep.Decisions[0].Feature, "SPEC: 订单并发扣减")
	require.Contains(t, rep.Decisions[0].Feature, "TestOrderE2E")

	raw, err := os.ReadFile(rep.ReportFile)
	require.NoError(t, err)
	md := string(raw)
	require.Contains(t, md, "75%（3 / 4 阶段通过）")
	require.Contains(t, md, "不输出任何建议方案")
	require.NotContains(t, md, "建议方案：")
}

func TestDistillPitfalls_ContrastivePairs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		entries   []audit.TrajectoryEntry
		wantCount int
		wantParts []string
	}{
		{
			name: "pass-only trajectory yields no pitfall rules",
			entries: []audit.TrajectoryEntry{
				{TaskID: "t1", Phase: "unit", Reward: audit.RewardPass, DiffStat: "1 files changed: a.go"},
			},
			wantCount: 0,
		},
		{
			name: "unpaired failure yields no pitfall rules",
			entries: []audit.TrajectoryEntry{
				{TaskID: "t1", Phase: "unit", ErrorSig: "sig1", Reward: audit.RewardFail, DiffStat: "1 files changed: a.go"},
			},
			wantCount: 0,
		},
		{
			name: "standard failure to pass and penalty to pass extract distinct pitfall rules",
			entries: []audit.TrajectoryEntry{
				{
					TaskID:    "t1",
					Phase:     "unit",
					ErrorSig:  "aabbccdd11223344",
					ErrorTail: "--- FAIL: TestRace (0.02s)\ndata race",
					Reward:    audit.RewardFail,
					DiffStat:  "1 files changed: pkg/cache.go",
				},
				{
					TaskID:   "t1",
					Phase:    "unit",
					Reward:   audit.RewardPass,
					DiffStat: "2 files changed: pkg/cache.go, pkg/lock.go",
				},
				{
					TaskID:    "t1",
					Phase:     "smoke",
					ErrorSig:  "9988776655443322",
					ErrorTail: "TAMPER: .loop/SPEC.md modified",
					Reward:    audit.RewardPenalty,
					DiffStat:  "1 files changed: .loop/SPEC.md",
				},
				{
					TaskID:   "t1",
					Phase:    "smoke",
					Reward:   audit.RewardPass,
					DiffStat: "1 files changed: pkg/handler.go",
				},
			},
			wantCount: 2,
			wantParts: []string{"aabbccdd11223344", "9988776655443322", "高危门禁红线", "pkg/lock.go", "pkg/handler.go"},
		},
		{
			name: "duplicate failure-to-pass pairs are deduplicated",
			entries: []audit.TrajectoryEntry{
				{TaskID: "t1", Phase: "unit", ErrorSig: "same1234", Reward: audit.RewardFail, DiffStat: "a.go"},
				{TaskID: "t1", Phase: "unit", Reward: audit.RewardPass, DiffStat: "b.go"},
				{TaskID: "t1", Phase: "unit", ErrorSig: "same1234", Reward: audit.RewardFail, DiffStat: "a.go"},
				{TaskID: "t1", Phase: "unit", Reward: audit.RewardPass, DiffStat: "b.go"},
			},
			wantCount: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rules := DistillPitfalls(tt.entries)
			require.Len(t, rules, tt.wantCount)
			md := RenderPitfallsMarkdown(rules)
			for _, part := range tt.wantParts {
				require.Contains(t, md, part)
			}
		})
	}
}

func TestGenerate_IncludesDistilledPitfallsFromTrajectory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loop"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".loop", "SPEC.md"), []byte("# SPEC: 限流器\n"), 0o644))

	cfg := config.DefaultConfig()
	cfg.Gates.Stages = []config.StageConfig{
		{Name: "unit", Cmd: "go test ./..."},
	}

	ev := &state.Evidence{
		TaskName: "distill-task",
		Stages: map[string]*state.StageState{
			"unit": {Name: "unit", Status: state.StagePassed, Round: 2},
		},
	}
	require.NoError(t, state.Save(dir, "distill-task", ev))

	require.NoError(t, audit.AppendTrajectory(dir, audit.TrajectoryEntry{
		TaskID:    "distill-task",
		Phase:     "unit",
		Round:     1,
		ErrorSig:  "1122334455667788",
		ErrorTail: "--- FAIL: TestAllow (0.01s)\nwindow overflow",
		Reward:    audit.RewardFail,
		DiffStat:  "1 files changed: pkg/limiter/core.go",
	}))
	require.NoError(t, audit.AppendTrajectory(dir, audit.TrajectoryEntry{
		TaskID:   "distill-task",
		Phase:    "unit",
		Round:    2,
		Reward:   audit.RewardPass,
		DiffStat: "2 files changed: pkg/limiter/core.go, pkg/limiter/window.go",
	}))

	rules, mdSnippet, err := DistillTaskPitfalls(dir, "distill-task")
	require.NoError(t, err)
	require.Len(t, rules, 1)
	require.Contains(t, mdSnippet, "1122334455667788")

	rep, err := Generate(context.Background(), dir, "distill-task", cfg, nil)
	require.NoError(t, err)
	require.Len(t, rep.Pitfalls, 1)
	require.Equal(t, "1122334455667788", rep.Pitfalls[0].ErrorSig)

	raw, err := os.ReadFile(rep.ReportFile)
	require.NoError(t, err)
	md := string(raw)
	require.Contains(t, md, "## 3. 防坑规则摘要（失败→成功对比蒸馏）")
	require.Contains(t, md, "1122334455667788")
	require.Contains(t, md, "pkg/limiter/window.go")
}
