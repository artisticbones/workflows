// Package runlog provides opt-in progress logging for CLI operations.
package runlog

import (
	"context"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
)

type loggerKey struct{}

// WithLogger attaches a logger to an execution without changing global output.
func WithLogger(ctx context.Context, logger log.Logger) context.Context {
	return context.WithValue(ctx, loggerKey{}, logger)
}

// From returns the execution logger, or a silent logger for library callers.
func From(ctx context.Context) log.Logger {
	if logger, ok := ctx.Value(loggerKey{}).(log.Logger); ok {
		return logger
	}
	return log.NewNopLogger()
}

// Start logs progress until the caller reports completion with the returned function.
// Errors are returned to the CLI separately and may contain raw agent output.
func Start(ctx context.Context, operation string, fields ...any) func(error) {
	return start(ctx, operation, 30*time.Second, fields...)
}

func start(ctx context.Context, operation string, interval time.Duration, fields ...any) func(error) {
	logger, ok := ctx.Value(loggerKey{}).(log.Logger)
	if !ok {
		return func(error) {}
	}
	logger = log.With(logger, fields...)
	began := time.Now()
	_ = level.Info(logger).Log("msg", operation+" started")
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				_ = level.Info(logger).Log("msg", operation+" running", "elapsed", time.Since(began).Round(time.Second))
			case <-ctx.Done():
				return
			case <-done:
				return
			}
		}
	}()
	var once sync.Once
	return func(err error) {
		once.Do(func() {
			close(done)
			<-stopped
			l, result := level.Info(logger), " completed"
			if err != nil {
				l, result = level.Error(logger), " failed"
			}
			_ = l.Log("msg", operation+result, "duration", time.Since(began).Round(time.Millisecond))
		})
	}
}
