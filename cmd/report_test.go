package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/artisticbones/workflows/pkg/state"
)

func TestReportCmd_ErrorsWithoutEvidenceInBothModes(t *testing.T) {
	dir := t.TempDir()

	origTargetDir := targetDir
	origTask := reportTask
	origJSON := reportJSON
	t.Cleanup(func() {
		targetDir = origTargetDir
		reportTask = origTask
		reportJSON = origJSON
	})

	for _, asJSON := range []bool{false, true} {
		targetDir = dir
		reportTask = "missing-cli-task"
		reportJSON = asJSON
		reportCmd.SetContext(context.Background())

		err := reportCmd.RunE(reportCmd, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "missing-cli-task")
		require.Contains(t, err.Error(), "looper run")
		require.NoFileExists(t, state.ReportPath(dir, "missing-cli-task"))
	}
}
