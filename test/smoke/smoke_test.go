//go:build smoke

package smoke

import (
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func smokeSLA() time.Duration {
	raw := envOr("SMOKE_SLA_MS", "500")
	ms, err := strconv.Atoi(raw)
	if err != nil || ms <= 0 {
		return 500 * time.Millisecond
	}
	return time.Duration(ms) * time.Millisecond
}

// TestSmoke_Healthz checks core service availability and SLA latency after build/deploy.
// Configurable via BASE_URL, SMOKE_HEALTH_PATH, SMOKE_SLA_MS, and SMOKE_EXPECT_BODY.
func TestSmoke_Healthz(t *testing.T) {
	sla := smokeSLA()
	baseURL := strings.TrimRight(envOr("BASE_URL", "http://localhost:8080"), "/")
	healthPath := "/" + strings.TrimLeft(envOr("SMOKE_HEALTH_PATH", "/healthz"), "/")
	expectBody := envOr("SMOKE_EXPECT_BODY", "ok")

	client := &http.Client{Timeout: 3 * time.Second}
	url := baseURL + healthPath

	start := time.Now()
	resp, err := client.Get(url)
	cost := time.Since(start)
	if err != nil {
		t.Fatalf("SMK-01 request %s failed: %v", url, err)
	}
	defer resp.Body.Close()

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("SMK-01 read body failed: %v", err)
	}
	body := string(bodyBytes)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SMK-01 status = %d, want 200, body=%s", resp.StatusCode, body)
	}
	if expectBody != "" && !strings.Contains(body, expectBody) {
		t.Fatalf("SMK-01 body = %q, want to contain %q", body, expectBody)
	}
	if cost > sla {
		t.Fatalf("SMK-01 latency = %v, exceeds SLA %v", cost, sla)
	}
}
