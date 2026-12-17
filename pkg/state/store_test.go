package state

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTailLines(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		in       string
		maxLines int
		want     string
	}{
		{name: "empty input", in: "  \r\n", maxLines: 5, want: ""},
		{name: "under limit normalizes CRLF", in: "a\r\nb\r\n", maxLines: 5, want: "a\nb"},
		{name: "over limit keeps tail", in: "l1\nl2\nl3\nl4\n", maxLines: 2, want: "l3\nl4"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, TailLines(tt.in, tt.maxLines))
		})
	}
}

func TestLoadSaveRoundTrip(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ev, err := Load(dir, "task-1")
	require.NoError(t, err)
	require.Equal(t, "task-1", ev.TaskName)

	st := ev.Stage("unit")
	st.Status = StagePassed
	st.Round = 1
	require.NoError(t, Save(dir, "task-1", ev))

	loaded, err := Load(dir, "task-1")
	require.NoError(t, err)
	require.Equal(t, StagePassed, loaded.Stage("unit").Status)
	require.Equal(t, 1, loaded.Stage("unit").Round)
}

func TestSave_AtomicAndPersistsV2Fields(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ev, err := Load(dir, "atomic-task")
	require.NoError(t, err)

	ev.CurrentPhase = "mock"
	ev.ProtectedHashes = map[string]string{
		".loop/SPEC.md": "abc123",
	}
	ev.BreakerState = &BreakerState{
		Status:                 "CIRCUIT_TRIPPED",
		Tripped:                true,
		Reason:                 "CIRCUIT_TRIPPED: identical error fingerprint",
		LastErrorFingerprint:   "0123456789abcdef",
		ConsecutiveSameError:   3,
		ConsecutiveTamperCount: 0,
		RecentFingerprints:     []string{"0123456789abcdef"},
	}

	// Write multiple times to verify atomic overwrite leaves no temp files behind.
	require.NoError(t, Save(dir, "atomic-task", ev))
	ev.CurrentRound = 2
	require.NoError(t, Save(dir, "atomic-task", ev))

	entries, err := os.ReadDir(filepath.Dir(EvidencePath(dir, "atomic-task")))
	require.NoError(t, err)
	for _, entry := range entries {
		require.False(t, strings.HasSuffix(entry.Name(), ".tmp"), "unexpected leftover temp file: %s", entry.Name())
	}

	loaded, err := Load(dir, "atomic-task")
	require.NoError(t, err)
	require.Equal(t, "mock", loaded.CurrentPhase)
	require.Equal(t, 2, loaded.CurrentRound)
	require.Equal(t, "abc123", loaded.ProtectedHashes[".loop/SPEC.md"])
	require.NotNil(t, loaded.BreakerState)
	require.True(t, loaded.BreakerState.Tripped)
	require.Equal(t, "CIRCUIT_TRIPPED", loaded.BreakerState.Status)
	require.Equal(t, 3, loaded.BreakerState.ConsecutiveSameError)
}
