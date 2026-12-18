package state

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestArchiveKeepsRunsSeparateFromLiveState(t *testing.T) {
	t.Parallel()
	root, wt := t.TempDir(), t.TempDir()
	task := "feat/subtask"
	require.NoError(t, Save(wt, task, &Evidence{TaskName: task, CurrentRound: 1}))
	dir := filepath.Dir(EvidencePath(wt, task))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "secret.txt"), []byte("not an artifact"), 0600))
	first, err := Archive(root, wt, task)
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(first, "evidence.json"))
	require.NoFileExists(t, filepath.Join(first, "secret.txt"))
	require.NoError(t, Save(wt, task, &Evidence{TaskName: task, CurrentRound: 2}))
	second, err := Archive(root, wt, task)
	require.NoError(t, err)
	require.NotEqual(t, first, second)
	latest, err := LatestArchive(root, task)
	require.NoError(t, err)
	require.Equal(t, second, latest)
	original, err := Load(root, filepath.Join(task, "runs", filepath.Base(first)))
	require.NoError(t, err)
	require.Equal(t, 1, original.CurrentRound)
	live, err := Load(root, task)
	require.NoError(t, err)
	require.Zero(t, live.CurrentRound)
	require.NoError(t, os.Mkdir(filepath.Join(dir, "REPORT.md"), 0700))
	_, err = Archive(root, wt, task)
	require.Error(t, err)
	entries, err := os.ReadDir(filepath.Dir(first))
	require.NoError(t, err)
	require.Len(t, entries, 2)
	_, err = Archive(root, wt, "../escape")
	require.Error(t, err)
}
