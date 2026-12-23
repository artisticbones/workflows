package report

import (
	"context"
	"encoding/json"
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

func TestDistillPitfalls_ContrastivePairs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		entries   []state.TrajectoryEntry
		wantCount int
		wantParts []string
	}{
		{
			name: "pass-only trajectory yields no pitfall rules",
			entries: []state.TrajectoryEntry{
				{TaskID: "t1", Phase: "unit", Reward: state.RewardPass, DiffStat: "1 files changed: a.go"},
			},
			wantCount: 0,
		},
		{
			name: "unpaired failure yields no pitfall rules",
			entries: []state.TrajectoryEntry{
				{TaskID: "t1", Phase: "unit", ErrorSig: "sig1", Reward: state.RewardFail, DiffStat: "1 files changed: a.go"},
			},
			wantCount: 0,
		},
		{
			name: "standard failure to pass and penalty to pass extract distinct pitfall rules",
			entries: []state.TrajectoryEntry{
				{
					TaskID:    "t1",
					Phase:     "unit",
					ErrorSig:  "aabbccdd11223344",
					ErrorTail: "--- FAIL: TestRace (0.02s)\ndata race",
					Reward:    state.RewardFail,
					DiffStat:  "1 files changed: pkg/cache.go",
				},
				{
					TaskID:   "t1",
					Phase:    "unit",
					Reward:   state.RewardPass,
					DiffStat: "2 files changed: pkg/cache.go, pkg/lock.go",
				},
				{
					TaskID:        "t1",
					Phase:         "smoke",
					ErrorSig:      "9988776655443322",
					ErrorTail:     "TAMPER: .loop/SPEC.md modified",
					Reward:        state.RewardPenalty,
					FailureKind:   state.FailureKindTamper,
					ViolatedFiles: []string{".loop/SPEC.md"},
					RestoredFiles: []string{".loop/SPEC.md"},
					DiffStat:      "1 files changed: pkg/handler.go; violated: .loop/SPEC.md",
				},
				{
					TaskID:   "t1",
					Phase:    "smoke",
					Reward:   state.RewardPass,
					DiffStat: "1 files changed: pkg/handler.go",
				},
			},
			wantCount: 2,
			wantParts: []string{"aabbccdd11223344", "9988776655443322", "受保护文件红线", "违规文件", "已还原/清理文件", ".loop/SPEC.md", "pkg/lock.go", "pkg/handler.go"},
		},
		{
			name: "duplicate failure-to-pass pairs are deduplicated even when fail diff differs",
			entries: []state.TrajectoryEntry{
				{TaskID: "t1", Phase: "unit", ErrorSig: "same1234", Reward: state.RewardFail, DiffStat: "a.go"},
				{TaskID: "t1", Phase: "unit", Reward: state.RewardPass, DiffStat: "b.go"},
				{TaskID: "t1", Phase: "unit", ErrorSig: "same1234", Reward: state.RewardFail, DiffStat: "c.go"},
				{TaskID: "t1", Phase: "unit", Reward: state.RewardPass, DiffStat: "b.go"},
			},
			wantCount: 1,
		},
		{
			name: "tamper failure-to-pass pairs with different violated files remain distinct",
			entries: []state.TrajectoryEntry{
				{TaskID: "t1", Phase: "unit", ErrorSig: "tamper1", Reward: state.RewardPenalty, FailureKind: state.FailureKindTamper, ViolatedFiles: []string{"a_test.go"}, DiffStat: "1 files changed: app.go; violated: a_test.go"},
				{TaskID: "t1", Phase: "unit", Reward: state.RewardPass, DiffStat: "1 files changed: app.go"},
				{TaskID: "t1", Phase: "unit", ErrorSig: "tamper1", Reward: state.RewardPenalty, FailureKind: state.FailureKindTamper, ViolatedFiles: []string{"b_test.go"}, DiffStat: "1 files changed: app.go; violated: b_test.go"},
				{TaskID: "t1", Phase: "unit", Reward: state.RewardPass, DiffStat: "1 files changed: app.go"},
			},
			wantCount: 2,
			wantParts: []string{"a_test.go", "b_test.go"},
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

	require.NoError(t, state.AppendTrajectory(dir, state.TrajectoryEntry{
		TaskID:    "distill-task",
		Phase:     "unit",
		Round:     1,
		ErrorSig:  "1122334455667788",
		ErrorTail: "--- FAIL: TestAllow (0.01s)\nwindow overflow",
		Reward:    state.RewardFail,
		DiffStat:  "1 files changed: pkg/limiter/core.go",
	}))
	require.NoError(t, state.AppendTrajectory(dir, state.TrajectoryEntry{
		TaskID:   "distill-task",
		Phase:    "unit",
		Round:    2,
		Reward:   state.RewardPass,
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

func dagSingleStageConfig() *config.Config {
	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.TestCmd = ""
	cfg.Gates.Stages = []config.StageConfig{
		{Name: "dag", Cmd: "go test ./..."},
	}
	return cfg
}

func TestGenerateAndLoadArchive_TamperCircuitBreakerDerivesBlockedAndDecision(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loop"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".loop", "SPEC.md"), []byte("# SPEC: 受保护测试守护\n"), 0o644))

	const taskName = "dag-C2_PROTECTED_TEST"
	const breakerReason = "protected files tampered 2 consecutive times"

	ev := &state.Evidence{
		TaskName:     taskName,
		CurrentPhase: "dag",
		CurrentRound: 2,
		Execution: &state.Execution{
			Blueprint:    "finder",
			FailurePhase: "gate",
			Agent:        "codex",
			Attempts:     2,
			StartedAt:    "2026-12-18T14:10:00Z",
			FinishedAt:   "2026-12-18T14:10:01Z",
			Status:       "failed",
			ChangedFiles: []string{},
		},
		BreakerState: &state.BreakerState{
			Status:                 state.BreakerStatusTripped,
			Tripped:                true,
			Reason:                 breakerReason,
			ConsecutiveTamperCount: 2,
		},
		Stages: map[string]*state.StageState{
			"dag": {
				Name:   "dag",
				Status: state.StagePending,
				Round:  2,
				LastErrorTail: "[tamper violation] protected files modified against SHA-256 baseline:\n" +
					"- pkg/finder/finder_test.go (auto-restored via git checkout; expected=aaa actual=bbb)",
			},
		},
		History: []state.RoundRecord{
			{
				Stage:         "dag",
				Round:         1,
				Decision:      "RETRY",
				Passed:        false,
				FailureCount:  1,
				FailureKind:   "tamper",
				ViolatedFiles: []string{"pkg/finder/finder_test.go"},
				RestoredFiles: []string{"pkg/finder/finder_test.go"},
			},
			{
				Stage:         "dag",
				Round:         2,
				Decision:      state.DecisionStopCircuitBreaker,
				Passed:        false,
				FailureCount:  1,
				FailureKind:   "tamper",
				ViolatedFiles: []string{"pkg/finder/finder_test.go"},
				RestoredFiles: []string{"pkg/finder/finder_test.go"},
			},
		},
	}
	require.NoError(t, state.Save(dir, taskName, ev))

	rep, err := Generate(context.Background(), dir, taskName, dagSingleStageConfig(), nil)
	require.NoError(t, err)

	// Verify structured Report fields.
	require.Equal(t, 0, rep.PassedStages)
	require.Equal(t, 1, rep.TotalStages)
	require.Equal(t, 0, rep.CompletionRate)
	require.Len(t, rep.Stages, 1)
	require.Equal(t, StageDisplayBlocked, rep.Stages[0].Status)
	require.Equal(t, breakerReason, rep.Stages[0].RollbackReason)

	require.Len(t, rep.Decisions, 1)
	d := rep.Decisions[0]
	require.Equal(t, "dag", d.Stage)
	require.Equal(t, breakerReason, d.Reason)
	require.Equal(t, state.DecisionStopCircuitBreaker, d.LastDecision)
	require.Equal(t, "tamper", d.FailureKind)
	require.Equal(t, []string{"pkg/finder/finder_test.go"}, d.ViolatedFiles)
	require.Equal(t, []string{"pkg/finder/finder_test.go"}, d.RestoredFiles)
	require.NotNil(t, d.BreakerState)
	require.True(t, d.BreakerState.Tripped)
	require.Equal(t, state.BreakerStatusTripped, d.BreakerState.Status)
	require.Equal(t, breakerReason, d.BreakerState.Reason)
	require.Contains(t, d.ErrorSummary, "pkg/finder/finder_test.go")

	// Verify report.json matches Markdown output.
	rawJSON, err := os.ReadFile(filepath.Join(filepath.Dir(rep.ReportFile), "report.json"))
	require.NoError(t, err)
	var diskRep Report
	require.NoError(t, json.Unmarshal(rawJSON, &diskRep))
	require.Len(t, diskRep.Stages, 1)
	require.Equal(t, StageDisplayBlocked, diskRep.Stages[0].Status)
	require.Len(t, diskRep.Decisions, 1)
	require.Equal(t, "tamper", diskRep.Decisions[0].FailureKind)

	rawMD, err := os.ReadFile(rep.ReportFile)
	require.NoError(t, err)
	md := string(rawMD)
	require.Contains(t, md, "节点状态为 `failed`")
	require.Contains(t, md, "执行在 `gate` 阶段中止")
	require.Contains(t, md, "`tamper`")
	require.Contains(t, md, "pkg/finder/finder_test.go")
	require.Contains(t, md, breakerReason)
	require.Contains(t, md, "| `dag` | `blocked` | 2 |")
	require.Contains(t, md, "### 决策项 1：阶段 `dag`")
	require.Contains(t, md, "`STOP_CIRCUIT_BREAKER`")
	require.NotContains(t, md, "| `dag` | `pending` |")
	require.NotContains(t, md, "无需要人工干预的决策项")
	require.NotContains(t, md, "所有阶段均已通过")
	require.NotContains(t, md, "尚无已回滚阶段的决策记录")
	require.NotContains(t, md, "建议方案：")

	// Simulate a legacy archive whose report.json still had pending + empty decisions,
	// while evidence.json has the exact tamper + STOP_CIRCUIT_BREAKER record.
	archiveDir := t.TempDir()
	evNoRestored := *ev
	evNoRestored.History = []state.RoundRecord{
		{Stage: "dag", Round: 1, Decision: "RETRY", FailureKind: "tamper", ViolatedFiles: []string{"pkg/finder/finder_test.go"}},
		{Stage: "dag", Round: 2, Decision: state.DecisionStopCircuitBreaker, FailureKind: "tamper", ViolatedFiles: []string{"pkg/finder/finder_test.go"}},
	}
	require.NoError(t, state.SaveJSON(filepath.Join(archiveDir, "evidence.json"), &evNoRestored))
	staleReport := Report{
		TaskName:    taskName,
		TotalStages: 1,
		Stages:      []StageSummary{{Name: "dag", Status: StageDisplayPending, Rounds: 2}},
		Decisions:   []HumanDecisionItem{},
		Execution:   evNoRestored.Execution,
		Breaker:     evNoRestored.BreakerState,
		History:     evNoRestored.History,
		ReportFile:  "REPORT.md",
	}
	require.NoError(t, state.SaveJSON(filepath.Join(archiveDir, "report.json"), &staleReport))

	archived, err := LoadArchive(archiveDir)
	require.NoError(t, err)
	require.Len(t, archived.Stages, 1)
	require.Equal(t, StageDisplayBlocked, archived.Stages[0].Status)
	require.Len(t, archived.Decisions, 1)
	require.Equal(t, "tamper", archived.Decisions[0].FailureKind)
	require.Equal(t, []string{"pkg/finder/finder_test.go"}, archived.Decisions[0].ViolatedFiles)
	require.Equal(t, []string{"pkg/finder/finder_test.go"}, archived.Decisions[0].RestoredFiles)
	archivedMD := RenderMarkdown(archived)
	require.Contains(t, archivedMD, "| `dag` | `blocked` | 2 |")
	require.NotContains(t, archivedMD, "| `dag` | `pending` |")
	require.NotContains(t, archivedMD, "所有阶段均已通过")
}

func TestGenerate_TerminalFailureModesProduceBlockedOrFailedAndDecisions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		ev             *state.Evidence
		wantStatus     StageDisplayStatus
		wantKind       string
		wantMDContains []string
	}{
		{
			name: "repeated identical error trips circuit breaker",
			ev: &state.Evidence{
				TaskName:     "same-err-task",
				CurrentPhase: "dag",
				Execution: &state.Execution{
					Status:       "failed",
					FailurePhase: "gate",
					Attempts:     3,
				},
				BreakerState: &state.BreakerState{
					Status:               state.BreakerStatusTripped,
					Tripped:              true,
					Reason:               "CIRCUIT_TRIPPED: identical error fingerprint deadbeef repeated 3 consecutive times",
					ConsecutiveSameError: 3,
				},
				Stages: map[string]*state.StageState{
					"dag": {Name: "dag", Status: state.StagePending, Round: 3, LastErrorTail: "--- FAIL: TestSame\nboom"},
				},
				History: []state.RoundRecord{
					{Stage: "dag", Round: 1, Decision: "RETRY", FailureKind: "command"},
					{Stage: "dag", Round: 2, Decision: "RETRY", FailureKind: "command"},
					{Stage: "dag", Round: 3, Decision: state.DecisionStopCircuitBreaker, FailureKind: "command"},
				},
			},
			wantStatus:     StageDisplayBlocked,
			wantKind:       "command",
			wantMDContains: []string{"| `dag` | `blocked` | 3 |", "identical error fingerprint", "### 决策项 1：阶段 `dag`"},
		},
		{
			name: "agent timeout marks stage failed and reports timeout",
			ev: &state.Evidence{
				TaskName:     "timeout-task",
				CurrentPhase: "dag",
				Execution: &state.Execution{
					Status:       "timeout",
					FailurePhase: "agent",
					Attempts:     1,
				},
				Stages: map[string]*state.StageState{},
			},
			wantStatus:     StageDisplayFailed,
			wantKind:       "timeout",
			wantMDContains: []string{"节点状态为 `timeout`", "| `dag` | `failed` | 0 |", "timeout", "### 决策项 1：阶段 `dag`"},
		},
		{
			name: "agent canceled marks stage failed and reports canceled",
			ev: &state.Evidence{
				TaskName:     "canceled-task",
				CurrentPhase: "dag",
				Execution: &state.Execution{
					Status:       "canceled",
					FailurePhase: "agent",
					Attempts:     1,
				},
				Stages: map[string]*state.StageState{},
			},
			wantStatus:     StageDisplayFailed,
			wantKind:       "canceled",
			wantMDContains: []string{"节点状态为 `canceled`", "| `dag` | `failed` | 0 |", "canceled", "### 决策项 1：阶段 `dag`"},
		},
		{
			name: "agent execution failed marks stage failed and generates decision",
			ev: &state.Evidence{
				TaskName:     "agent-fail-task",
				CurrentPhase: "dag",
				Execution: &state.Execution{
					Status:       "failed",
					FailurePhase: "agent",
					Attempts:     1,
				},
				Stages: map[string]*state.StageState{},
			},
			wantStatus:     StageDisplayFailed,
			wantKind:       "agent",
			wantMDContains: []string{"节点状态为 `failed`", "| `dag` | `failed` | 0 |", "### 决策项 1：阶段 `dag`"},
		},
		{
			name: "gate command final failure marks stage failed and generates decision",
			ev: &state.Evidence{
				TaskName:     "gate-fail-task",
				CurrentPhase: "dag",
				Execution: &state.Execution{
					Status:       "failed",
					FailurePhase: "gate",
					Attempts:     0,
				},
				Stages: map[string]*state.StageState{
					"dag": {Name: "dag", Status: state.StagePending, Round: 1, LastErrorTail: "FAIL pkg/foo"},
				},
				History: []state.RoundRecord{
					{Stage: "dag", Round: 1, Decision: "RETRY", FailureKind: "command"},
				},
			},
			wantStatus:     StageDisplayFailed,
			wantKind:       "command",
			wantMDContains: []string{"| `dag` | `failed` | 1 |", "FAIL pkg/foo", "### 决策项 1：阶段 `dag`"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			require.NoError(t, state.Save(dir, tt.ev.TaskName, tt.ev))

			rep, err := Generate(context.Background(), dir, tt.ev.TaskName, dagSingleStageConfig(), nil)
			require.NoError(t, err)
			require.Len(t, rep.Stages, 1)
			require.Equal(t, tt.wantStatus, rep.Stages[0].Status)
			require.Len(t, rep.Decisions, 1)
			require.Equal(t, tt.wantKind, rep.Decisions[0].FailureKind)

			rawJSON, err := os.ReadFile(filepath.Join(filepath.Dir(rep.ReportFile), "report.json"))
			require.NoError(t, err)
			var diskRep Report
			require.NoError(t, json.Unmarshal(rawJSON, &diskRep))
			require.Equal(t, rep.Stages[0].Status, diskRep.Stages[0].Status)
			require.Len(t, diskRep.Decisions, 1)

			rawMD, err := os.ReadFile(rep.ReportFile)
			require.NoError(t, err)
			md := string(rawMD)
			for _, want := range tt.wantMDContains {
				require.Contains(t, md, want)
			}
			require.NotContains(t, md, "所有阶段均已通过")
			require.NotContains(t, md, "无需要人工干预的决策项")
			require.NotContains(t, md, "建议方案：")
		})
	}
}

func TestGenerate_PassedDAGNodeRemainsPassed(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ev := &state.Evidence{
		TaskName:     "dag-green",
		CurrentPhase: "dag",
		Execution: &state.Execution{
			Status:       "gate_passed",
			Attempts:     1,
			ChangedFiles: []string{"pkg/ok/ok.go"},
		},
		BreakerState: &state.BreakerState{Status: "OK", Tripped: false},
		Stages: map[string]*state.StageState{
			"dag": {Name: "dag", Status: state.StagePassed, Round: 1},
		},
		History: []state.RoundRecord{
			{Stage: "dag", Round: 1, Decision: "PASS", Passed: true},
		},
	}
	require.NoError(t, state.Save(dir, "dag-green", ev))

	rep, err := Generate(context.Background(), dir, "dag-green", dagSingleStageConfig(), nil)
	require.NoError(t, err)
	require.Equal(t, 100, rep.CompletionRate)
	require.Equal(t, 1, rep.PassedStages)
	require.Equal(t, 1, rep.TotalStages)
	require.Len(t, rep.Stages, 1)
	require.Equal(t, StageDisplayPassed, rep.Stages[0].Status)
	require.Empty(t, rep.Decisions)

	rawMD, err := os.ReadFile(rep.ReportFile)
	require.NoError(t, err)
	md := string(rawMD)
	require.Contains(t, md, "| `dag` | `passed` | 1 | - |")
	require.Contains(t, md, "无需要人工干预的决策项，所有阶段均已通过。")
}

func TestGenerate_ZeroStagesIsNotTreatedAsAllPassed(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ev := &state.Evidence{
		TaskName: "zero-stages",
		Stages:   map[string]*state.StageState{},
	}
	require.NoError(t, state.Save(dir, "zero-stages", ev))

	cfg := config.DefaultConfig()
	cfg.Gates.TestCmd = ""
	cfg.Gates.Stages = nil

	rep, err := Generate(context.Background(), dir, "zero-stages", cfg, nil)
	require.NoError(t, err)
	require.Equal(t, 0, rep.PassedStages)
	require.Equal(t, 0, rep.TotalStages)
	require.False(t, allStagesPassed(rep))

	rawMD, err := os.ReadFile(rep.ReportFile)
	require.NoError(t, err)
	md := string(rawMD)
	require.NotContains(t, md, "所有阶段均已通过")
	require.Contains(t, md, "0 / 0")
}

func TestGenerate_MissingEvidenceReturnsErrorWithoutWritingReport(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	_, err := Generate(context.Background(), dir, "missing-task", dagSingleStageConfig(), nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "missing-task")
	require.Contains(t, err.Error(), "looper run")
	require.NoFileExists(t, state.ReportPath(dir, "missing-task"))
}

func TestGenerate_StopMaxRoundsRolledBackDerivesFailedAndDecision(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.TestCmd = ""
	cfg.Gates.Stages = []config.StageConfig{
		{Name: "mock", Cmd: "go test ./...", ContinueOnFail: true},
		{Name: "unit", Cmd: "go test ./..."},
	}

	ev := &state.Evidence{
		TaskName:     "max-rounds-task",
		CurrentPhase: "unit",
		CurrentRound: 4,
		Stages: map[string]*state.StageState{
			"mock": {
				Name:           "mock",
				Status:         state.StageRolledBack,
				Round:          2,
				RollbackReason: "MAX_ROUNDS_EXCEEDED (2/2)",
			},
			"unit": {
				Name:           "unit",
				Status:         state.StageRolledBack,
				Round:          2,
				RollbackReason: "MAX_ROUNDS_EXCEEDED (2/2)",
				LastErrorTail:  "--- FAIL: TestUnitLimit\nstill failing",
			},
		},
		History: []state.RoundRecord{
			{Stage: "mock", Round: 1, Decision: "RETRY", FailureKind: "command"},
			{Stage: "mock", Round: 2, Decision: state.DecisionStageRolledBack, FailureKind: "command", RolledBack: true},
			{Stage: "unit", Round: 1, Decision: "RETRY", FailureKind: "command"},
			{Stage: "unit", Round: 2, Decision: state.DecisionStopMaxRounds, FailureKind: "command", RolledBack: true},
		},
	}
	require.NoError(t, state.Save(dir, "max-rounds-task", ev))

	rep, err := Generate(context.Background(), dir, "max-rounds-task", cfg, nil)
	require.NoError(t, err)
	require.Len(t, rep.Stages, 2)
	require.Equal(t, StageDisplayRolledBack, rep.Stages[0].Status)
	require.Equal(t, StageDisplayFailed, rep.Stages[1].Status)
	require.Equal(t, "MAX_ROUNDS_EXCEEDED (2/2)", rep.Stages[1].RollbackReason)

	require.Len(t, rep.Decisions, 2)
	require.Equal(t, "mock", rep.Decisions[0].Stage)
	require.Equal(t, state.DecisionStageRolledBack, rep.Decisions[0].LastDecision)
	require.Equal(t, "unit", rep.Decisions[1].Stage)
	require.Equal(t, state.DecisionStopMaxRounds, rep.Decisions[1].LastDecision)
	require.Equal(t, "command", rep.Decisions[1].FailureKind)

	rawMD, err := os.ReadFile(rep.ReportFile)
	require.NoError(t, err)
	md := string(rawMD)
	require.Contains(t, md, "| `mock` | `rolled_back` | 2 |")
	require.Contains(t, md, "| `unit` | `failed` | 2 | MAX_ROUNDS_EXCEEDED (2/2) |")
	require.Contains(t, md, "`STOP_MAX_ROUNDS`")
	require.NotContains(t, md, "所有阶段均已通过")
}

func TestGenerate_PendingResumeDerivesFailedAndAgentDecision(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.TestCmd = ""
	cfg.Gates.Stages = []config.StageConfig{
		{Name: "unit", Cmd: "go test ./..."},
		{Name: "e2e", Cmd: "go test -tags=e2e ./..."},
	}

	ev := &state.Evidence{
		TaskName:     "resume-task",
		CurrentPhase: "unit",
		PendingResume: &state.ResumeState{
			Agent:  "codex",
			Stage:  "unit",
			Round:  1,
			Reason: "agent process exited with status 1",
		},
		Stages: map[string]*state.StageState{
			"unit": {Name: "unit", Status: state.StagePending, Round: 1},
		},
		History: []state.RoundRecord{
			{Stage: "unit", Round: 1, Decision: "RETRY"},
		},
	}
	require.NoError(t, state.Save(dir, "resume-task", ev))

	rep, err := Generate(context.Background(), dir, "resume-task", cfg, nil)
	require.NoError(t, err)
	require.Len(t, rep.Stages, 2)
	require.Equal(t, StageDisplayFailed, rep.Stages[0].Status)
	require.Equal(t, "agent process exited with status 1", rep.Stages[0].RollbackReason)
	require.Equal(t, StageDisplayPending, rep.Stages[1].Status)

	require.Len(t, rep.Decisions, 1)
	require.Equal(t, "unit", rep.Decisions[0].Stage)
	require.Equal(t, "agent", rep.Decisions[0].FailureKind)
	require.Equal(t, "agent process exited with status 1", rep.Decisions[0].Reason)
	require.Contains(t, rep.Decisions[0].ErrorSummary, "agent process exited with status 1")
}

func TestGenerate_MultiStageBreakerOnlyMarksActiveStageBlocked(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.TestCmd = ""
	cfg.Gates.Stages = []config.StageConfig{
		{Name: "unit", Cmd: "go test ./..."},
		{Name: "e2e", Cmd: "go test -tags=e2e ./..."},
	}

	const e2eReason = "CIRCUIT_TRIPPED: e2e identical error repeated 3 consecutive times"
	ev := &state.Evidence{
		TaskName:     "multi-stage-breaker",
		CurrentPhase: "e2e",
		BreakerState: &state.BreakerState{
			Status:               state.BreakerStatusTripped,
			Tripped:              true,
			Reason:               e2eReason,
			ConsecutiveSameError: 3,
		},
		Stages: map[string]*state.StageState{
			"unit": {Name: "unit", Status: state.StagePending, Round: 1},
			"e2e":  {Name: "e2e", Status: state.StagePending, Round: 3, LastErrorTail: "e2e failure"},
		},
		History: []state.RoundRecord{
			{Stage: "unit", Round: 1, Decision: "RETRY", FailureKind: "command", BreakerState: &state.BreakerState{Status: "OK"}},
			{Stage: "e2e", Round: 3, Decision: state.DecisionStopCircuitBreaker, FailureKind: "command", BreakerState: &state.BreakerState{
				Status:               state.BreakerStatusTripped,
				Tripped:              true,
				Reason:               e2eReason,
				ConsecutiveSameError: 3,
			}},
		},
	}
	require.NoError(t, state.Save(dir, "multi-stage-breaker", ev))

	rep, err := Generate(context.Background(), dir, "multi-stage-breaker", cfg, nil)
	require.NoError(t, err)
	require.Len(t, rep.Stages, 2)
	require.Equal(t, StageDisplayPending, rep.Stages[0].Status)
	require.Empty(t, rep.Stages[0].RollbackReason)
	require.Equal(t, StageDisplayBlocked, rep.Stages[1].Status)
	require.Equal(t, e2eReason, rep.Stages[1].RollbackReason)

	require.Len(t, rep.Decisions, 1)
	require.Equal(t, "e2e", rep.Decisions[0].Stage)
	require.Equal(t, e2eReason, rep.Decisions[0].Reason)
}

func TestGenerate_ZeroStagesWithTerminalFailureRecordsDecision(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ev := &state.Evidence{
		TaskName:     "zero-stage-fail",
		CurrentPhase: "dag",
		Execution: &state.Execution{
			Status:       "failed",
			FailurePhase: "initialization",
			Attempts:     0,
		},
		Stages: map[string]*state.StageState{},
	}
	require.NoError(t, state.Save(dir, "zero-stage-fail", ev))

	cfg := config.DefaultConfig()
	cfg.Gates.TestCmd = ""
	cfg.Gates.Stages = nil

	rep, err := Generate(context.Background(), dir, "zero-stage-fail", cfg, nil)
	require.NoError(t, err)
	require.Equal(t, 0, rep.TotalStages)
	require.False(t, allStagesPassed(rep))
	require.Len(t, rep.Decisions, 1)
	require.Equal(t, "dag", rep.Decisions[0].Stage)
	require.Equal(t, "initialization", rep.Decisions[0].FailureKind)

	rawMD, err := os.ReadFile(rep.ReportFile)
	require.NoError(t, err)
	md := string(rawMD)
	require.Contains(t, md, "### 决策项 1：阶段 `dag`")
	require.NotContains(t, md, "所有阶段均已通过")
}

func TestLoadArchive_WithoutEvidencePreservesFailedStatusAndDecision(t *testing.T) {
	t.Parallel()

	archiveDir := t.TempDir()
	stored := Report{
		TaskName:    "report-only-archive",
		TotalStages: 1,
		Stages: []StageSummary{
			{Name: "unit", Status: StageDisplayFailed, Rounds: 1, RollbackReason: "agent process exited with status 1"},
		},
		Decisions: []HumanDecisionItem{
			{
				Stage:         "unit",
				Feature:       "SPEC: 支付回调",
				Reason:        "agent process exited with status 1",
				LastDecision:  "RETRY",
				FailureKind:   "agent",
				ViolatedFiles: []string{"pkg/pay/pay_test.go"},
				RestoredFiles: []string{"pkg/pay/pay_test.go"},
				BreakerState:  &state.BreakerState{Status: "OK"},
				ErrorSummary:  "exit status 1",
			},
		},
		ReportFile: "REPORT.md",
	}
	require.NoError(t, state.SaveJSON(filepath.Join(archiveDir, "report.json"), &stored))

	loaded, err := LoadArchive(archiveDir)
	require.NoError(t, err)
	require.Len(t, loaded.Stages, 1)
	require.Equal(t, StageDisplayFailed, loaded.Stages[0].Status)
	require.Equal(t, "agent process exited with status 1", loaded.Stages[0].RollbackReason)

	require.Len(t, loaded.Decisions, 1)
	d := loaded.Decisions[0]
	require.Equal(t, "unit", d.Stage)
	require.Equal(t, "RETRY", d.LastDecision)
	require.Equal(t, "agent", d.FailureKind)
	require.Equal(t, []string{"pkg/pay/pay_test.go"}, d.ViolatedFiles)
	require.Equal(t, []string{"pkg/pay/pay_test.go"}, d.RestoredFiles)
	require.NotNil(t, d.BreakerState)
	require.Equal(t, "OK", d.BreakerState.Status)
	require.Equal(t, "exit status 1", d.ErrorSummary)
}

type fakeHistoryProvider struct {
	commits map[string]string
}

func (f fakeHistoryProvider) FileHistory(_ context.Context, _, _, file string) (bool, string) {
	commit, ok := f.commits[file]
	return ok, commit
}

func TestGenerate_UsesFileHistoryProviderInterface(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ev := &state.Evidence{
		TaskName:     "history-iface",
		BaseCommit:   "abc1234",
		CurrentPhase: "dag",
		Execution:    &state.Execution{Status: "failed", FailurePhase: "gate", Attempts: 1},
		Stages: map[string]*state.StageState{
			"dag": {
				Name:            "dag",
				Status:          state.StagePending,
				Round:           1,
				AllTouchedFiles: []string{"legacy/core.go", "new/feature.go"},
				LastErrorTail:   "FAIL legacy/core.go",
			},
		},
		History: []state.RoundRecord{
			{Stage: "dag", Round: 1, Decision: state.DecisionRetry, FailureKind: "command"},
		},
	}
	require.NoError(t, state.Save(dir, "history-iface", ev))

	rep, err := Generate(context.Background(), dir, "history-iface", dagSingleStageConfig(), fakeHistoryProvider{
		commits: map[string]string{"legacy/core.go": "9f8e7d6 2026-12-01 init legacy"},
	})
	require.NoError(t, err)
	require.Len(t, rep.Decisions, 1)
	d := rep.Decisions[0]
	require.True(t, d.InvolvesHistory)
	require.Equal(t, []HistoricalFileRef{{Path: "legacy/core.go", LastCommit: "9f8e7d6 2026-12-01 init legacy"}}, d.HistoricalFiles)
	require.Equal(t, []string{"new/feature.go"}, d.NewFiles)

	rawMD, err := os.ReadFile(rep.ReportFile)
	require.NoError(t, err)
	require.Contains(t, string(rawMD), "9f8e7d6 2026-12-01 init legacy")
	require.Contains(t, string(rawMD), "`new/feature.go`")
}

func TestGenerate_NonActiveRolledBackStageNotTaintedByActiveExecutionFailure(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.Gates.LintCmd = ""
	cfg.Gates.TestCmd = ""
	cfg.Gates.Stages = []config.StageConfig{
		{Name: "mock", Cmd: "go test ./...", ContinueOnFail: true},
		{Name: "e2e", Cmd: "go test -tags=e2e ./..."},
	}

	ev := &state.Evidence{
		TaskName:     "non-active-exec-isolation",
		CurrentPhase: "e2e",
		Execution: &state.Execution{
			Status:       state.ExecStatusTimeout,
			FailurePhase: "agent",
			Attempts:     1,
		},
		Stages: map[string]*state.StageState{
			"mock": {Name: "mock", Status: state.StageRolledBack, Round: 2, RollbackReason: "PATCH_LOOP_OSCILLATION"},
			"e2e":  {Name: "e2e", Status: state.StagePending, Round: 0},
		},
		History: []state.RoundRecord{
			{Stage: "mock", Round: 2, Decision: state.DecisionStageRolledBack, RolledBack: true},
		},
	}
	require.NoError(t, state.Save(dir, "non-active-exec-isolation", ev))

	rep, err := Generate(context.Background(), dir, "non-active-exec-isolation", cfg, nil)
	require.NoError(t, err)
	require.Len(t, rep.Decisions, 2)
	require.Equal(t, "mock", rep.Decisions[0].Stage)
	require.Empty(t, rep.Decisions[0].FailureKind, "non-active rolled_back stage must not inherit active stage timeout")
	require.Equal(t, "e2e", rep.Decisions[1].Stage)
	require.Equal(t, state.ExecStatusTimeout, rep.Decisions[1].FailureKind)
}

func TestLoadArchive_WithoutEvidencePreservesBlockedAndZeroStageDecision(t *testing.T) {
	t.Parallel()

	// 1. Blocked stage with execution.status="failed" and no breaker/history must stay blocked.
	dir1 := t.TempDir()
	storedBlocked := Report{
		TaskName:    "blocked-no-ev",
		TotalStages: 1,
		Execution:   &state.Execution{Status: state.ExecStatusFailed, FailurePhase: "gate"},
		Stages: []StageSummary{
			{Name: "dag", Status: StageDisplayBlocked, Rounds: 2, RollbackReason: "CIRCUIT_TRIPPED: tamper"},
		},
		Decisions: []HumanDecisionItem{
			{Stage: "dag", Feature: "SPEC: Guard", Reason: "CIRCUIT_TRIPPED: tamper", FailureKind: state.FailureKindTamper},
		},
		ReportFile: "REPORT.md",
	}
	require.NoError(t, state.SaveJSON(filepath.Join(dir1, "report.json"), &storedBlocked))

	loaded1, err := LoadArchive(dir1)
	require.NoError(t, err)
	require.Len(t, loaded1.Stages, 1)
	require.Equal(t, StageDisplayBlocked, loaded1.Stages[0].Status)
	require.Equal(t, "CIRCUIT_TRIPPED: tamper", loaded1.Stages[0].RollbackReason)

	// 2. 0/0 terminal failure archive without evidence.json must preserve decision metadata.
	dir2 := t.TempDir()
	storedZero := Report{
		TaskName:    "zero-no-ev",
		TotalStages: 0,
		Execution:   &state.Execution{Status: state.ExecStatusFailed, FailurePhase: "initialization"},
		Stages:      []StageSummary{},
		Decisions: []HumanDecisionItem{
			{
				Stage:         "initialization",
				Feature:       "SPEC: Bootstrap",
				Reason:        "init boom",
				ViolatedFiles: []string{".loop/SPEC.md"},
				RestoredFiles: []string{".loop/SPEC.md"},
				ErrorSummary:  "missing baseline",
			},
		},
		ReportFile: "REPORT.md",
	}
	require.NoError(t, state.SaveJSON(filepath.Join(dir2, "report.json"), &storedZero))

	loaded2, err := LoadArchive(dir2)
	require.NoError(t, err)
	require.Len(t, loaded2.Decisions, 1)
	require.Equal(t, "SPEC: Bootstrap", loaded2.Decisions[0].Feature)
	require.Equal(t, "init boom", loaded2.Decisions[0].Reason)
	require.Equal(t, []string{".loop/SPEC.md"}, loaded2.Decisions[0].ViolatedFiles)
	require.Equal(t, []string{".loop/SPEC.md"}, loaded2.Decisions[0].RestoredFiles)
	require.Equal(t, "missing baseline", loaded2.Decisions[0].ErrorSummary)
}
