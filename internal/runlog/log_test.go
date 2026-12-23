package runlog

import (
	"bytes"
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"
)

func TestProgressStopsAfterFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		ctx, activity := WithActivity(WithLogger(context.Background(), log.NewLogfmtLogger(&out)))
		activity.AddStdout(42)
		activity.AddStderr(7)
		probe := func() []any {
			return append(activity.Fields(), "dirty_files", 3)
		}
		done := StartWithProbe(ctx, "agent", probe, "attempt", 2)
		time.Sleep(31 * time.Second)
		synctest.Wait()
		require.Contains(t, out.String(), "agent running")
		require.Contains(t, out.String(), "attempt=2")
		require.Contains(t, out.String(), "stdout_bytes=42")
		require.Contains(t, out.String(), "stderr_bytes=7")
		require.Contains(t, out.String(), "last_output_ago=")
		require.Contains(t, out.String(), "dirty_files=3")
		done(nil)
		done(nil)
		require.Contains(t, out.String(), "agent completed")
		size := out.Len()
		time.Sleep(time.Minute)
		require.Equal(t, size, out.Len())
	})
}
