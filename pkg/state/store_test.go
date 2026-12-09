package state

import (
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
