package report

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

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
