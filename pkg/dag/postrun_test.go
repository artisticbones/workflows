package dag

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/artisticbones/workflows/pkg/config"
)

func TestBlueprintValidate_PostRun(t *testing.T) {
	tests := []struct {
		name    string
		postRun *config.PostRunConfig
		wantErr string
	}{
		{
			name:    "valid advisory",
			postRun: &config.PostRunConfig{Cmd: "echo ok", TimeoutSec: 30, MinScore: 0},
		},
		{
			name:    "valid score gate",
			postRun: &config.PostRunConfig{Cmd: "evaluator score", MinScore: 80},
		},
		{
			name:    "negative timeout",
			postRun: &config.PostRunConfig{Cmd: "echo ok", TimeoutSec: -1},
			wantErr: "post_run.timeout_sec must be >= 0",
		},
		{
			name:    "score above 100",
			postRun: &config.PostRunConfig{Cmd: "echo ok", MinScore: 101},
			wantErr: "post_run.min_score must be between 0 and 100",
		},
		{
			name:    "score below 0",
			postRun: &config.PostRunConfig{Cmd: "echo ok", MinScore: -5},
			wantErr: "post_run.min_score must be between 0 and 100",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bp := &Blueprint{
				Version: "1",
				Name:    "test-bp",
				PostRun: tc.postRun,
				Nodes:   []NodeSpec{{ID: "a", GateCmd: "echo ok"}},
			}
			err := bp.Validate()
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}

func TestParseScoreEnvelope(t *testing.T) {
	tests := []struct {
		name      string
		stdout    string
		wantOK    bool
		wantRaw   float64
		wantFinal float64
	}{
		{
			name:      "pure json",
			stdout:    `{"raw_score": 71.0, "final_score": 59.0}`,
			wantOK:    true,
			wantRaw:   71.0,
			wantFinal: 59.0,
		},
		{
			name:      "log prefix then json last line",
			stdout:    "scoring complete\n{\"raw_score\":93.3,\"final_score\":93.3}\n",
			wantOK:    true,
			wantRaw:   93.3,
			wantFinal: 93.3,
		},
		{
			name:   "no json",
			stdout: "all good",
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env, ok := parseScoreEnvelope(tc.stdout)
			require.Equal(t, tc.wantOK, ok)
			if tc.wantOK {
				require.NotNil(t, env.RawScore)
				require.NotNil(t, env.FinalScore)
				require.InDelta(t, tc.wantRaw, *env.RawScore, 1e-6)
				require.InDelta(t, tc.wantFinal, *env.FinalScore, 1e-6)
			}
		})
	}
}

func TestScheduler_PostRunHookLifecycle(t *testing.T) {
	markerCmd := func(marker string) string {
		if runtime.GOOS == "windows" {
			return "echo %LOOPER_RUN_STATUS%:%LOOPER_BLUEPRINT_NAME% > \"" + marker + "\""
		}
		return "printf '%s:%s' \"$LOOPER_RUN_STATUS\" \"$LOOPER_BLUEPRINT_NAME\" > \"" + marker + "\""
	}
	failCmd := func() string {
		if runtime.GOOS == "windows" {
			return "exit /b 2"
		}
		return "exit 2"
	}
	jsonScoreCmd := func(jsonStr string) string {
		if runtime.GOOS == "windows" {
			return "echo " + jsonStr
		}
		return "printf '%s\\n' '" + jsonStr + "'"
	}

	t.Run("runs on passed and records env vars", func(t *testing.T) {
		dir := t.TempDir()
		marker := filepath.Join(dir, "status.txt")
		bp := &Blueprint{
			Version: "1",
			Name:    "bp-pass",
			PostRun: &config.PostRunConfig{Cmd: markerCmd(marker)},
			Nodes:   []NodeSpec{{ID: "a", GateCmd: "echo ok"}},
		}
		sched := NewScheduler(Options{
			RootDir: dir,
			Runner:  func(_ context.Context, _ NodeSpec) (string, error) { return "ok", nil },
		})
		_, err := sched.Run(context.Background(), bp)
		require.NoError(t, err)
		got, err := os.ReadFile(marker)
		require.NoError(t, err)
		require.Contains(t, string(got), "passed:bp-pass")
	})

	t.Run("runs on failed run in advisory mode", func(t *testing.T) {
		dir := t.TempDir()
		marker := filepath.Join(dir, "status.txt")
		bp := &Blueprint{
			Version: "1",
			Name:    "bp-fail",
			PostRun: &config.PostRunConfig{Cmd: markerCmd(marker), FailOnError: false},
			Nodes:   []NodeSpec{{ID: "a", GateCmd: "echo ok"}},
		}
		nodeErr := errors.New("boom")
		sched := NewScheduler(Options{
			RootDir: dir,
			Runner:  func(_ context.Context, _ NodeSpec) (string, error) { return "", nodeErr },
		})
		_, err := sched.Run(context.Background(), bp)
		require.ErrorIs(t, err, nodeErr)
		got, readErr := os.ReadFile(marker)
		require.NoError(t, readErr)
		require.Contains(t, string(got), "failed:bp-fail")
	})

	t.Run("advisory ignores failing hook", func(t *testing.T) {
		dir := t.TempDir()
		bp := &Blueprint{
			Version: "1",
			Name:    "bp-adv",
			PostRun: &config.PostRunConfig{Cmd: failCmd(), FailOnError: false},
			Nodes:   []NodeSpec{{ID: "a", GateCmd: "echo ok"}},
		}
		sched := NewScheduler(Options{
			RootDir: dir,
			Runner:  func(_ context.Context, _ NodeSpec) (string, error) { return "ok", nil },
		})
		_, err := sched.Run(context.Background(), bp)
		require.NoError(t, err)
	})

	t.Run("fail_on_error blocks on failing hook", func(t *testing.T) {
		dir := t.TempDir()
		bp := &Blueprint{
			Version: "1",
			Name:    "bp-strict",
			PostRun: &config.PostRunConfig{Cmd: failCmd(), FailOnError: true},
			Nodes:   []NodeSpec{{ID: "a", GateCmd: "echo ok"}},
		}
		sched := NewScheduler(Options{
			RootDir: dir,
			Runner:  func(_ context.Context, _ NodeSpec) (string, error) { return "ok", nil },
		})
		_, err := sched.Run(context.Background(), bp)
		require.ErrorContains(t, err, "post_run hook failed")
	})

	t.Run("min_score blocks below threshold", func(t *testing.T) {
		dir := t.TempDir()
		bp := &Blueprint{
			Version: "1",
			Name:    "bp-score-low",
			PostRun: &config.PostRunConfig{Cmd: jsonScoreCmd(`{"raw_score":71,"final_score":59}`), MinScore: 70},
			Nodes:   []NodeSpec{{ID: "a", GateCmd: "echo ok"}},
		}
		sched := NewScheduler(Options{
			RootDir: dir,
			Runner:  func(_ context.Context, _ NodeSpec) (string, error) { return "ok", nil },
		})
		_, err := sched.Run(context.Background(), bp)
		require.ErrorContains(t, err, "below required min_score")
	})

	t.Run("min_score passes at or above threshold", func(t *testing.T) {
		dir := t.TempDir()
		bp := &Blueprint{
			Version: "1",
			Name:    "bp-score-ok",
			PostRun: &config.PostRunConfig{Cmd: jsonScoreCmd(`{"raw_score":88,"final_score":88}`), MinScore: 70},
			Nodes:   []NodeSpec{{ID: "a", GateCmd: "echo ok"}},
		}
		sched := NewScheduler(Options{
			RootDir: dir,
			Runner:  func(_ context.Context, _ NodeSpec) (string, error) { return "ok", nil },
		})
		_, err := sched.Run(context.Background(), bp)
		require.NoError(t, err)
	})

	t.Run("runs on paused run", func(t *testing.T) {
		dir := t.TempDir()
		marker := filepath.Join(dir, "status.txt")
		bp := &Blueprint{
			Version: "1",
			Name:    "bp-paused",
			PostRun: &config.PostRunConfig{Cmd: markerCmd(marker)},
			Nodes:   []NodeSpec{{ID: "a", GateCmd: "echo ok"}},
		}
		sched := NewScheduler(Options{
			RootDir: dir,
			Runner:  func(_ context.Context, _ NodeSpec) (string, error) { return "", ErrAgentPaused },
		})
		_, err := sched.Run(context.Background(), bp)
		require.ErrorIs(t, err, ErrAgentPaused)
		got, readErr := os.ReadFile(marker)
		require.NoError(t, readErr)
		require.Contains(t, string(got), "paused:bp-paused")
	})
}
