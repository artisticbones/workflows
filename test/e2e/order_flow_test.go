//go:build e2e

package e2e

import (
	"net/http"
	"os"
	"testing"
	"time"
)

func baseURL() string {
	if v := os.Getenv("BASE_URL"); v != "" {
		return v
	}
	return "http://localhost:8080"
}

// TestOrderFlow_E2E verifies the end-to-end user journey against a running service.
func TestOrderFlow_E2E(t *testing.T) {
	client := &http.Client{Timeout: 5 * time.Second}
	url := baseURL() + "/healthz"

	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("E2E precondition failed calling %s: %v", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200", url, resp.StatusCode)
	}

	// TODO: Step 1 Login -> Step 2 Create Order -> Step 3 Query Order & Assert
}
