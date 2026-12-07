//go:build integration

package integration

import (
	"os"
	"testing"
)

// TestOrderRepo_Integration verifies real DB/Cache behavior against test/docker-compose.test.yml.
func TestOrderRepo_Integration(t *testing.T) {
	dsn := os.Getenv("TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TEST_DB_DSN not set; run via `make test-integration` with compose env")
	}

	// TODO: Connect to real test DB, seed data, execute repository method, and assert persisted state.
	t.Logf("Running integration test against DSN: %s", dsn)
}
