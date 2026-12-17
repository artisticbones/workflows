package audit

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestComputeReward(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		passed    bool
		penalized bool
		want      float64
	}{
		{name: "clean pass yields 1.0", passed: true, penalized: false, want: RewardPass},
		{name: "normal failure yields 0.0", passed: false, penalized: false, want: RewardFail},
		{name: "tamper or rollback yields -1.0", passed: false, penalized: true, want: RewardPenalty},
		{name: "penalized takes precedence over passed", passed: true, penalized: true, want: RewardPenalty},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, ComputeReward(tt.passed, tt.penalized))
		})
	}
}

func TestTrajectory_AppendAndLoadJSONL(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	entries, err := LoadTrajectory(dir, "missing-task")
	require.NoError(t, err)
	require.Nil(t, entries)

	require.Error(t, AppendTrajectory(dir, TrajectoryEntry{TaskID: "", Reward: RewardPass}))
	require.Error(t, AppendTrajectory(dir, TrajectoryEntry{TaskID: "t1", Reward: 0.5}))

	want := []TrajectoryEntry{
		{
			TaskID:    "t1",
			Phase:     "unit",
			Round:     1,
			ErrorSig:  "deadbeef00112233",
			ErrorTail: "--- FAIL: TestOrder (0.01s)",
			Reward:    RewardFail,
			DiffStat:  "1 files changed: pkg/order/service.go",
		},
		{
			TaskID:    "t1",
			Phase:     "unit",
			Round:     2,
			ErrorSig:  "cafebabe44556677",
			ErrorTail: "TAMPER: protected files modified",
			Reward:    RewardPenalty,
			DiffStat:  "1 files changed: pkg/order/service_test.go",
		},
		{
			TaskID:   "t1",
			Phase:    "unit",
			Round:    3,
			ErrorSig: "",
			Reward:   RewardPass,
			DiffStat: "2 files changed: pkg/order/service.go, pkg/order/lock.go",
		},
	}

	for _, e := range want {
		require.NoError(t, AppendTrajectory(dir, e))
	}

	raw, err := os.ReadFile(TrajectoryPath(dir, "t1"))
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	require.Len(t, lines, 3, "trajectory must be newline-delimited JSONL")

	got, err := LoadTrajectory(dir, "t1")
	require.NoError(t, err)
	require.Len(t, got, 3)
	for i := range want {
		require.NotEmpty(t, got[i].Timestamp)
		require.Equal(t, want[i].TaskID, got[i].TaskID)
		require.Equal(t, want[i].Phase, got[i].Phase)
		require.Equal(t, want[i].Round, got[i].Round)
		require.Equal(t, want[i].ErrorSig, got[i].ErrorSig)
		require.Equal(t, want[i].Reward, got[i].Reward)
		require.Equal(t, want[i].DiffStat, got[i].DiffStat)
	}
}
