package dag

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/artisticbones/workflows/pkg/state"
)

func TestBuildGraphView_StaticBlueprint(t *testing.T) {
	t.Parallel()

	bp, err := LoadBlueprint(filepath.Join("..", "..", "examples", "BLUEPRINT.yaml"))
	require.NoError(t, err)

	view, err := BuildGraphView(bp, nil, 3)
	require.NoError(t, err)
	require.Equal(t, bp.Name, view.Name)
	require.Equal(t, NodeStatusPending, view.Status)
	require.Equal(t, 4, view.TotalNodes)
	require.Equal(t, 4, view.PendingNodes)
	require.Zero(t, view.PassedNodes)
	require.Len(t, view.Edges, 2)
	require.Len(t, view.SerialConflicts, 1)
	require.GreaterOrEqual(t, len(view.Waves), 2)
	require.Equal(t, 1, view.Waves[0].Wave)
}

func TestBuildGraphView_EnrichesFromLiveAndArchivedEvidence(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	liveWT := filepath.Join(tmp, "wt-b")
	archDir := filepath.Join(tmp, "arch-a")
	require.NoError(t, os.MkdirAll(archDir, 0o755))

	require.NoError(t, state.Save(liveWT, "dag-N2", &state.Evidence{
		TaskName:     "dag-N2",
		CurrentPhase: "smoke",
		CurrentRound: 2,
		BreakerState: &state.BreakerState{Status: state.BreakerStatusOK},
		PendingResume: &state.ResumeState{
			Agent: "codex",
			Stage: "smoke",
			Round: 2,
		},
	}))
	require.NoError(t, state.SaveJSON(filepath.Join(archDir, "evidence.json"), &state.Evidence{
		TaskName:     "dag-N1",
		CurrentPhase: "unit",
		CurrentRound: 1,
		BreakerState: &state.BreakerState{Status: state.BreakerStatusTripped, Tripped: true},
	}))

	bp := &Blueprint{
		Version:     "1",
		Name:        "graph-bp",
		MergePolicy: MergePolicyManual,
		Nodes: []NodeSpec{
			{ID: "N1", WriteSet: []string{"pkg/a/"}, GateCmd: "echo a"},
			{ID: "N2", DependsOn: []string{"N1"}, WriteSet: []string{"pkg/b/"}, GateCmd: "echo b"},
			{ID: "N3", DependsOn: []string{"N2"}, WriteSet: []string{"pkg/c/"}, GateCmd: "echo c"},
		},
	}
	score := 88.5
	st := &BlueprintRunState{
		Name:              "graph-bp",
		Status:            BlueprintStatusPaused,
		MergePolicy:       MergePolicyManual,
		IntegrationBranch: "loop/graph-bp",
		PostRun:           &PostRunResult{Passed: true, ExitCode: 0, DurationMS: 120, FinalScore: &score},
		Nodes: map[string]*NodeRunState{
			"N1": {ID: "N1", TaskName: "dag-N1", Status: NodeStatusFailed, Attempts: 3, ArchivedDir: archDir, LastError: "breaker tripped\nline 2"},
			"N2": {ID: "N2", TaskName: "dag-N2", Status: NodeStatusPaused, Attempts: 2, Worktree: liveWT},
			"N3": {ID: "N3", TaskName: "dag-N3", Status: NodeStatusSkipped},
		},
	}

	view, err := BuildGraphView(bp, st, 2)
	require.NoError(t, err)
	require.Equal(t, 3, view.TotalNodes)
	require.Equal(t, 1, view.FailedNodes)
	require.Equal(t, 1, view.PausedNodes)
	require.Equal(t, 1, view.SkippedNodes)

	n1 := view.Waves[0].Nodes[0]
	require.True(t, n1.BreakerTripped)
	require.Equal(t, "unit", n1.CurrentStage)
	require.Equal(t, 1, n1.Round)

	n2 := view.Waves[1].Nodes[0]
	require.True(t, n2.PendingResume)
	require.Equal(t, "smoke", n2.CurrentStage)
	require.Equal(t, 2, n2.Round)

	ascii := RenderGraphASCII(view)
	require.Contains(t, ascii, "Blueprint: graph-bp")
	require.Contains(t, ascii, "branch=loop/graph-bp")
	require.Contains(t, ascii, "[FAIL] N1")
	require.Contains(t, ascii, state.BreakerStatusTripped)
	require.Contains(t, ascii, "[PAUS] N2")
	require.Contains(t, ascii, "smoke r2")
	require.Contains(t, ascii, "pending_resume")
	require.Contains(t, ascii, "<- depends_on: N1")
	require.Contains(t, ascii, "final_score=88.5")

	mermaid := RenderGraphMermaid(view)
	require.Contains(t, mermaid, "flowchart LR")
	require.Contains(t, mermaid, "subgraph W1[\"Wave 1\"]")
	require.Contains(t, mermaid, "N1 --> N2")
	require.Contains(t, mermaid, ":::failed")
	require.Contains(t, mermaid, ":::paused")
	require.Contains(t, mermaid, ":::skipped")
	require.Contains(t, mermaid, "classDef passed")
}

func TestBuildGraphView_FallbackWithoutBlueprint(t *testing.T) {
	t.Parallel()

	st := &BlueprintRunState{
		Name:        "state-only",
		Status:      BlueprintStatusPassed,
		MergePolicy: MergePolicyAuto,
		Nodes: map[string]*NodeRunState{
			"B": {ID: "B", Status: NodeStatusPassed},
			"A": {ID: "A", Status: NodeStatusPassed},
		},
	}

	view, err := BuildGraphView(nil, st, 0)
	require.NoError(t, err)
	require.Len(t, view.Waves, 1)
	require.Equal(t, "A", view.Waves[0].Nodes[0].ID)
	require.Equal(t, "B", view.Waves[0].Nodes[1].ID)
	require.Equal(t, 2, view.PassedNodes)
}

func TestIsTerminalBlueprintStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		status string
		want   bool
	}{
		{BlueprintStatusRunning, false},
		{NodeStatusPending, false},
		{BlueprintStatusPassed, true},
		{BlueprintStatusFailed, true},
		{BlueprintStatusPaused, true},
		{BlueprintStatusMerged, true},
		{BlueprintStatusCleaned, true},
	}
	for _, tt := range tests {
		t.Run(tt.status, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, IsTerminalBlueprintStatus(tt.status))
		})
	}
}

func TestBuildGraphView_UsesRunStateMaxConcurrencyAndEscapesMermaid(t *testing.T) {
	t.Parallel()

	bp := &Blueprint{
		Version:        "1",
		Name:           "conc-bp",
		MaxConcurrency: 3,
		Nodes: []NodeSpec{
			{ID: "N1", WriteSet: []string{"pkg/a/"}, GateCmd: "echo 1"},
			{ID: "N2", WriteSet: []string{"pkg/a/sub.go"}, GateCmd: "echo 2"},
			{ID: "N3", WriteSet: []string{"pkg/c/"}, GateCmd: "echo 3"},
		},
	}
	st := &BlueprintRunState{
		Name:           "conc-bp",
		Status:         BlueprintStatusRunning,
		MergePolicy:    MergePolicyAuto,
		MaxConcurrency: 1,
		Nodes: map[string]*NodeRunState{
			"N1": {ID: "N1", TaskName: "dag-N1", Status: NodeStatusRunning},
		},
	}
	view, err := BuildGraphView(bp, st, 0)
	require.NoError(t, err)
	require.Equal(t, 1, view.MaxConcurrency)
	require.Len(t, view.Waves, 3)

	// Verify both BreakerTripped and PendingResume appear and Mermaid special chars are sanitized.
	view.Waves[0].Nodes[0].BreakerTripped = true
	view.Waves[0].Nodes[0].PendingResume = true
	view.Waves[0].Nodes[0].CurrentStage = "unit\"[1]\n<x>#;"
	view.Waves[0].Nodes[0].Round = 2

	ascii := RenderGraphASCII(view)
	require.Contains(t, ascii, state.BreakerStatusTripped)
	require.Contains(t, ascii, "pending_resume")

	mermaid := RenderGraphMermaid(view)
	require.Contains(t, mermaid, `-. "write_set" .-`)
	require.Contains(t, mermaid, "pending_resume")
	require.Contains(t, mermaid, state.BreakerStatusTripped)
	require.NotContains(t, mermaid, `"unit"`)
	require.NotContains(t, mermaid, "[1]")
}

func FuzzRenderGraph(f *testing.F) {
	f.Add("N1", "unit\n\"[x]\"<y>#;", "err\r\nboom", 2, 100)
	f.Add("N2", "", "short", 0, 2)
	f.Add("N3", "\xff\xfe", "unicode 错误文本", 5, 0)
	f.Fuzz(func(t *testing.T, id, stage, lastErr string, round, maxLen int) {
		_ = singleLinePreview(lastErr, maxLen)
		view := &GraphView{
			Name:       "fuzz-bp",
			Status:     BlueprintStatusRunning,
			TotalNodes: 1,
			Waves: []GraphWave{{
				Wave: 1,
				Nodes: []GraphNode{{
					ID:             id,
					Wave:           1,
					Status:         NodeStatusPaused,
					CurrentStage:   stage,
					Round:          round,
					BreakerTripped: true,
					PendingResume:  true,
					LastError:      lastErr,
				}},
			}},
		}
		require.NotEmpty(t, RenderGraphASCII(view))
		require.Contains(t, RenderGraphMermaid(view), "flowchart LR")
	})
}
