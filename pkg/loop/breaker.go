package loop

import (
	"github.com/artisticbones/workflows/pkg/gate"
	"github.com/artisticbones/workflows/pkg/state"
)

// Keep the original loop API for clients using the standalone breaker.
const (
	BreakerStatusOK       = gate.BreakerStatusOK
	BreakerStatusTripped  = gate.BreakerStatusTripped
	DefaultSameErrorLimit = gate.DefaultSameErrorLimit
	DefaultTamperLimit    = gate.DefaultTamperLimit
)

// CircuitBreaker uses the same counters as every gate verification.
type CircuitBreaker = gate.CircuitBreaker

// NewCircuitBreaker creates a breaker with custom thresholds.
func NewCircuitBreaker(sameErrorLimit, tamperLimit int) *CircuitBreaker {
	return gate.NewCircuitBreaker(sameErrorLimit, tamperLimit)
}

// NewCircuitBreakerFromState resumes the counters in a saved snapshot.
func NewCircuitBreakerFromState(st *state.BreakerState) *CircuitBreaker {
	return gate.NewCircuitBreakerFromState(st)
}

// NormalizeErrorLog removes volatile information before fingerprinting.
func NormalizeErrorLog(raw string) string { return gate.NormalizeErrorLog(raw) }

// ErrorFingerprint returns the normalized error fingerprint.
func ErrorFingerprint(raw string) string { return gate.ErrorFingerprint(raw) }
