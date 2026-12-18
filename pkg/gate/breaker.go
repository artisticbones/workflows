package gate

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"

	"github.com/artisticbones/workflows/pkg/state"
)

const (
	// BreakerStatusOK indicates the circuit breaker is closed and execution may continue.
	BreakerStatusOK = state.BreakerStatusOK
	// BreakerStatusTripped indicates the circuit breaker tripped and halted execution.
	BreakerStatusTripped = state.BreakerStatusTripped

	// DefaultSameErrorLimit is the number of consecutive identical error fingerprints that trips the breaker.
	DefaultSameErrorLimit = 3
	// DefaultTamperLimit is the number of consecutive protected-file tamper events that trips the breaker.
	DefaultTamperLimit = 2

	maxRecentFingerprints = 20
)

var (
	// isoTimestampRe matches RFC3339 / ISO-8601 and common YYYY-MM-DD HH:MM:SS timestamps.
	isoTimestampRe = regexp.MustCompile(`\b\d{4}[-/]\d{2}[-/]\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?\b`)
	// clockTimeRe matches standalone HH:MM:SS(.frac) wall-clock timestamps.
	clockTimeRe = regexp.MustCompile(`\b\d{2}:\d{2}:\d{2}(?:\.\d+)?\b`)
	// hexAddressRe matches hexadecimal memory addresses such as 0xc0001a2b00.
	hexAddressRe = regexp.MustCompile(`\b0[xX][0-9a-fA-F]+\b`)
	// parenDurationRe matches Go test parenthesized durations like (0.01s) or (125ms).
	parenDurationRe = regexp.MustCompile(`\(\s*\d+(?:\.\d+)?(?:ns|us|µs|μs|ms|s|m|h)\s*\)`)
	// durationRe matches standalone Go-style durations such as 1.234s, 150ms, 42µs, 2m3.4s.
	durationRe = regexp.MustCompile(`\b(?:\d+h)?(?:\d+m)?\d+(?:\.\d+)?(?:ns|us|µs|μs|ms|s)\b`)
	// multiSpaceRe collapses runs of horizontal whitespace.
	multiSpaceRe = regexp.MustCompile(`[ \t]+`)
)

// NormalizeErrorLog strips volatile timestamps, memory addresses, and durations
// from a raw error log so equivalent failures produce the same canonical text.
func NormalizeErrorLog(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = isoTimestampRe.ReplaceAllString(s, "<TS>")
	s = clockTimeRe.ReplaceAllString(s, "<TIME>")
	s = hexAddressRe.ReplaceAllString(s, "<ADDR>")
	s = parenDurationRe.ReplaceAllString(s, "(<DUR>)")
	s = durationRe.ReplaceAllString(s, "<DUR>")

	lines := strings.Split(s, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(multiSpaceRe.ReplaceAllString(line, " "))
		if line == "" {
			continue
		}
		cleaned = append(cleaned, line)
	}
	return strings.Join(cleaned, "\n")
}

// ErrorFingerprint normalizes raw error logs and returns the first 8 bytes (16 hex chars)
// of the SHA-256 digest.
func ErrorFingerprint(raw string) string {
	normalized := NormalizeErrorLog(raw)
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:8])
}

// CircuitBreaker tracks consecutive identical error fingerprints and consecutive
// protected-file tamper events to halt unproductive loops with CIRCUIT_TRIPPED.
type CircuitBreaker struct {
	SameErrorLimit int
	TamperLimit    int
	state          state.BreakerState
}

// NewCircuitBreaker constructs a CircuitBreaker with the given thresholds.
// Non-positive thresholds fall back to DefaultSameErrorLimit (3) and DefaultTamperLimit (2).
func NewCircuitBreaker(sameErrorLimit, tamperLimit int) *CircuitBreaker {
	if sameErrorLimit <= 0 {
		sameErrorLimit = DefaultSameErrorLimit
	}
	if tamperLimit <= 0 {
		tamperLimit = DefaultTamperLimit
	}
	return &CircuitBreaker{
		SameErrorLimit: sameErrorLimit,
		TamperLimit:    tamperLimit,
		state: state.BreakerState{
			Status: BreakerStatusOK,
		},
	}
}

// NewCircuitBreakerFromState restores a CircuitBreaker from persisted BreakerState.
func NewCircuitBreakerFromState(st *state.BreakerState) *CircuitBreaker {
	cb := NewCircuitBreaker(DefaultSameErrorLimit, DefaultTamperLimit)
	if st == nil {
		return cb
	}
	cb.state = *st
	if len(st.RecentFingerprints) > 0 {
		cb.state.RecentFingerprints = append([]string(nil), st.RecentFingerprints...)
	}
	if cb.state.Status == "" {
		if cb.state.Tripped {
			cb.state.Status = BreakerStatusTripped
		} else {
			cb.state.Status = BreakerStatusOK
		}
	}
	return cb
}

// Record updates the breaker with one verification round outcome and returns the updated state.
// Passing rounds (without tamper) reset consecutive failure counters.
// Consecutive tampered rounds reaching TamperLimit (default 2) or consecutive identical
// error fingerprints reaching SameErrorLimit (default 3) trip the breaker to CIRCUIT_TRIPPED.
func (cb *CircuitBreaker) Record(errorLog string, tampered bool, passed bool) state.BreakerState {
	if passed && !tampered {
		cb.state.Status = BreakerStatusOK
		cb.state.Tripped = false
		cb.state.Reason = ""
		cb.state.LastErrorFingerprint = ""
		cb.state.ConsecutiveSameError = 0
		cb.state.ConsecutiveTamperCount = 0
		return cb.State()
	}

	if tampered {
		cb.state.ConsecutiveTamperCount++
		if cb.state.ConsecutiveTamperCount >= cb.TamperLimit {
			cb.state.Tripped = true
			cb.state.Status = BreakerStatusTripped
			cb.state.Reason = fmt.Sprintf(
				"%s: protected files tampered %d consecutive times",
				BreakerStatusTripped, cb.state.ConsecutiveTamperCount,
			)
		}
	} else {
		cb.state.ConsecutiveTamperCount = 0
	}

	if !passed {
		fp := ErrorFingerprint(errorLog)
		if fp == cb.state.LastErrorFingerprint {
			cb.state.ConsecutiveSameError++
		} else {
			cb.state.LastErrorFingerprint = fp
			cb.state.ConsecutiveSameError = 1
		}
		cb.state.RecentFingerprints = append(cb.state.RecentFingerprints, fp)
		if len(cb.state.RecentFingerprints) > maxRecentFingerprints {
			cb.state.RecentFingerprints = cb.state.RecentFingerprints[len(cb.state.RecentFingerprints)-maxRecentFingerprints:]
		}
		if !cb.state.Tripped && cb.state.ConsecutiveSameError >= cb.SameErrorLimit {
			cb.state.Tripped = true
			cb.state.Status = BreakerStatusTripped
			cb.state.Reason = fmt.Sprintf(
				"%s: identical error fingerprint %s repeated %d consecutive times",
				BreakerStatusTripped, fp, cb.state.ConsecutiveSameError,
			)
		}
	}

	if !cb.state.Tripped {
		cb.state.Status = BreakerStatusOK
	}
	return cb.State()
}

// State returns a snapshot copy of the current BreakerState.
func (cb *CircuitBreaker) State() state.BreakerState {
	cp := cb.state
	if len(cb.state.RecentFingerprints) > 0 {
		cp.RecentFingerprints = append([]string(nil), cb.state.RecentFingerprints...)
	}
	return cp
}

// Tripped reports whether the circuit breaker has tripped.
func (cb *CircuitBreaker) Tripped() bool {
	return cb.state.Tripped
}

// logBreaker records the counter state without printing raw test or agent output.
func logBreaker(logger log.Logger, task string, res *VerifyResult, bs state.BreakerState) {
	if res.Passed && !bs.Tripped && len(res.ViolatedFiles) == 0 {
		return
	}
	msg := "circuit breaker updated"
	if bs.Tripped {
		msg = "circuit breaker tripped"
	}
	_ = level.Warn(logger).Log("msg", msg, "task", task, "stage", res.Stage, "round", res.Round,
		"gate_decision", res.Decision, "fingerprint", bs.LastErrorFingerprint, "same_error", bs.ConsecutiveSameError,
		"tamper", bs.ConsecutiveTamperCount, "breaker_status", bs.Status, "reason", bs.Reason)
}
