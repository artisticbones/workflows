// Package runlog provides opt-in progress logging for CLI operations.
package runlog

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
)

type loggerKey struct{}
type activityKey struct{}

// Activity tracks lightweight, redacted subprocess I/O progress for heartbeat logs.
type Activity struct {
	stdoutBytes atomic.Int64
	stderrBytes atomic.Int64
	lastOutput  atomic.Int64
}

// WithActivity attaches an Activity tracker to ctx.
func WithActivity(ctx context.Context) (context.Context, *Activity) {
	a := &Activity{}
	return context.WithValue(ctx, activityKey{}, a), a
}

// ActivityFrom returns the attached Activity tracker, or nil when absent.
func ActivityFrom(ctx context.Context) *Activity {
	if a, ok := ctx.Value(activityKey{}).(*Activity); ok {
		return a
	}
	return nil
}

// AddStdout records stdout bytes emitted by a subprocess.
func (a *Activity) AddStdout(n int) {
	if a == nil || n <= 0 {
		return
	}
	a.stdoutBytes.Add(int64(n))
	a.lastOutput.Store(time.Now().UnixNano())
}

// AddStderr records stderr bytes emitted by a subprocess.
func (a *Activity) AddStderr(n int) {
	if a == nil || n <= 0 {
		return
	}
	a.stderrBytes.Add(int64(n))
	a.lastOutput.Store(time.Now().UnixNano())
}

// Fields returns redacted logfmt key-value pairs describing observed I/O progress.
func (a *Activity) Fields() []any {
	if a == nil {
		return nil
	}
	fields := []any{
		"stdout_bytes", a.stdoutBytes.Load(),
		"stderr_bytes", a.stderrBytes.Load(),
	}
	if last := a.lastOutput.Load(); last > 0 {
		fields = append(fields, "last_output_ago", time.Since(time.Unix(0, last)).Round(time.Second))
	}
	return fields
}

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
	return start(ctx, operation, 30*time.Second, nil, fields...)
}

// StartWithProbe logs progress with optional extra dynamic key-value fields on each heartbeat tick.
func StartWithProbe(ctx context.Context, operation string, probe func() []any, fields ...any) func(error) {
	return start(ctx, operation, 30*time.Second, probe, fields...)
}

func start(ctx context.Context, operation string, interval time.Duration, probe func() []any, fields ...any) func(error) {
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
				kvs := []any{"msg", operation + " running", "elapsed", time.Since(began).Round(time.Second)}
				if probe != nil {
					kvs = append(kvs, probe()...)
				}
				_ = level.Info(logger).Log(kvs...)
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
