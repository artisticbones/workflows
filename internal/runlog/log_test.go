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
		ctx := WithLogger(context.Background(), log.NewLogfmtLogger(&out))
		done := Start(ctx, "agent", "attempt", 2)
		time.Sleep(31 * time.Second)
		synctest.Wait()
		require.Contains(t, out.String(), "agent running")
		require.Contains(t, out.String(), "attempt=2")
		done(nil)
		done(nil)
		require.Contains(t, out.String(), "agent completed")
		size := out.Len()
		time.Sleep(time.Minute)
		require.Equal(t, size, out.Len())
	})
}
