package gate

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/artisticbones/workflows/pkg/state"
)

func TestErrorFingerprint_IgnoresVolatileNoise(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		logA      string
		logB      string
		wantEqual bool
	}{
		{
			name:      "same error with different RFC3339 timestamps",
			logA:      "2026-12-17T10:00:01.123Z FAIL pkg/foo: expected 42 got 0",
			logB:      "2026-12-17T23:59:59.987+08:00 FAIL pkg/foo: expected 42 got 0",
			wantEqual: true,
		},
		{
			name:      "same error with different memory addresses and durations",
			logA:      "--- FAIL: TestBar (0.01s)\n\tpanic: nil pointer at 0xc0001a2b00 after 12.5ms",
			logB:      "--- FAIL: TestBar (1.42s)\r\n\tpanic: nil pointer at 0x1400099ff80 after 850µs",
			wantEqual: true,
		},
		{
			name:      "same error with different clock times and date slashes",
			logA:      "2026/01/02 08:15:30 error: connection refused (300ms)",
			logB:      "2026/12/31 22:45:10 error: connection refused (1.2s)",
			wantEqual: true,
		},
		{
			name:      "distinct failure messages produce distinct fingerprints",
			logA:      "--- FAIL: TestAlpha (0.01s)\n\texpected true",
			logB:      "--- FAIL: TestBeta (0.01s)\n\texpected false",
			wantEqual: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fpA := ErrorFingerprint(tt.logA)
			fpB := ErrorFingerprint(tt.logB)
			require.Len(t, fpA, 16)
			require.Len(t, fpB, 16)
			if tt.wantEqual {
				require.Equal(t, fpA, fpB)
			} else {
				require.NotEqual(t, fpA, fpB)
			}
		})
	}
}

func TestCircuitBreaker_TripsOnSameErrorOrConsecutiveTamper(t *testing.T) {
	t.Parallel()

	type step struct {
		errLog   string
		tampered bool
		passed   bool
	}

	tests := []struct {
		name           string
		steps          []step
		wantTripped    bool
		wantStatus     string
		wantReasonPart string
	}{
		{
			name: "3 consecutive identical fingerprints with noisy timestamps trips breaker",
			steps: []step{
				{errLog: "2026-12-17T01:00:01Z FAIL TestA (0.01s) ptr=0xc0001"},
				{errLog: "2026-12-17T01:00:02Z FAIL TestA (0.09s) ptr=0xc0002"},
				{errLog: "2026-12-17T01:00:03Z FAIL TestA (1.20s) ptr=0xc0003"},
			},
			wantTripped:    true,
			wantStatus:     BreakerStatusTripped,
			wantReasonPart: "identical error fingerprint",
		},
		{
			name: "2 identical errors then different error does not trip",
			steps: []step{
				{errLog: "FAIL TestA: expected 1"},
				{errLog: "FAIL TestA: expected 1"},
				{errLog: "FAIL TestB: expected 2"},
			},
			wantTripped: false,
			wantStatus:  BreakerStatusOK,
		},
		{
			name: "2 consecutive protected-file tamper events trips breaker",
			steps: []step{
				{errLog: "protected files modified: foo_test.go", tampered: true},
				{errLog: "protected files modified: bar_test.go", tampered: true},
			},
			wantTripped:    true,
			wantStatus:     BreakerStatusTripped,
			wantReasonPart: "protected files tampered 2 consecutive times",
		},
		{
			name: "passing round resets consecutive tamper and error counters",
			steps: []step{
				{errLog: "protected files modified: foo_test.go", tampered: true},
				{errLog: "", tampered: false, passed: true},
				{errLog: "protected files modified: foo_test.go", tampered: true},
			},
			wantTripped: false,
			wantStatus:  BreakerStatusOK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cb := NewCircuitBreaker(DefaultSameErrorLimit, DefaultTamperLimit)
			var last state.BreakerState
			for _, st := range tt.steps {
				last = cb.Record(st.errLog, st.tampered, st.passed)
			}
			require.Equal(t, tt.wantTripped, last.Tripped)
			require.Equal(t, tt.wantTripped, cb.Tripped())
			require.Equal(t, tt.wantStatus, last.Status)
			if tt.wantReasonPart != "" {
				require.Contains(t, last.Reason, tt.wantReasonPart)
			}
		})
	}
}

func TestNewCircuitBreakerFromState_PersistsProgressAcrossRounds(t *testing.T) {
	t.Parallel()

	cb1 := NewCircuitBreaker(0, 0)
	s1 := cb1.Record("2026-12-17T10:00:00Z FAIL TestPersist (0.10s)", false, false)
	s2 := cb1.Record("2026-12-17T10:01:00Z FAIL TestPersist (0.20s)", false, false)
	require.False(t, s1.Tripped)
	require.False(t, s2.Tripped)
	require.Equal(t, 2, s2.ConsecutiveSameError)

	// Restore in a fresh CircuitBreaker instance (simulating separate MCP / resume process).
	cb2 := NewCircuitBreakerFromState(&s2)
	s3 := cb2.Record("2026-12-17T10:02:00Z FAIL TestPersist (0.30s)", false, false)
	require.True(t, s3.Tripped)
	require.Equal(t, BreakerStatusTripped, s3.Status)
	require.Equal(t, 3, s3.ConsecutiveSameError)
}
