package loop

import (
	"github.com/artisticbones/workflows/pkg/gate"
	"github.com/artisticbones/workflows/pkg/state"
)

// Keep the original loop API for clients using the standalone breaker.
//
// Deprecated: Use the constants and types in pkg/gate or pkg/state directly.
const (
	BreakerStatusOK       = gate.BreakerStatusOK
	BreakerStatusTripped  = gate.BreakerStatusTripped
	DefaultSameErrorLimit = gate.DefaultSameErrorLimit
	DefaultTamperLimit    = gate.DefaultTamperLimit
)

// CircuitBreaker uses the same counters as every gate verification.
//
// Deprecated: Use gate.CircuitBreaker instead.
type CircuitBreaker = gate.CircuitBreaker

// NewCircuitBreaker creates a breaker with custom thresholds.
//
// Deprecated: Use gate.NewCircuitBreaker instead.
func NewCircuitBreaker(sameErrorLimit, tamperLimit int) *CircuitBreaker {
	return gate.NewCircuitBreaker(sameErrorLimit, tamperLimit)
}

// NewCircuitBreakerFromState resumes the counters in a saved snapshot.
//
// Deprecated: Use gate.NewCircuitBreakerFromState instead.
func NewCircuitBreakerFromState(st *state.BreakerState) *CircuitBreaker {
	return gate.NewCircuitBreakerFromState(st)
}

// NormalizeErrorLog removes volatile information before fingerprinting.
//
// Deprecated: Use gate.NormalizeErrorLog instead.
func NormalizeErrorLog(raw string) string { return gate.NormalizeErrorLog(raw) }

// ErrorFingerprint returns the normalized error fingerprint.
//
// Deprecated: Use gate.ErrorFingerprint instead.
func ErrorFingerprint(raw string) string { return gate.ErrorFingerprint(raw) }
