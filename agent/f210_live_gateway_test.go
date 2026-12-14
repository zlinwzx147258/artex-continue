package agent

import (
	"os"
	"strings"
	"testing"
)

// TestF210LiveProductionGatewayReachable is the "do not kill production" check.
// It talks to the REAL listening gateway only when F210_LIVE_GATEWAY is set, so
// the normal suite never touches a live service. The gateway answers with any
// HTTP status (typically 401/404 without a key); the assertion is that the
// request is DELIVERED rather than refused by safedial — i.e. that the guard's
// ModeSensitive default keeps loopback usable for http://127.0.0.1:8787/api/v1.
func TestF210LiveProductionGatewayReachable(t *testing.T) {
	base := strings.TrimSpace(os.Getenv("F210_LIVE_GATEWAY"))
	if base == "" {
		t.Skip("F210_LIVE_GATEWAY unset; live production gateway probe not requested")
	}
	t.Setenv("ARTEX_EGRESS_STRICT", "")
	t.Setenv("ARTEX_EGRESS_ALLOW_SENSITIVE", "")

	client, err := quotaAwareHTTPClient("", "")
	if err != nil {
		t.Fatalf("quotaAwareHTTPClient: %v", err)
	}
	// No API key on purpose: this must never consume a real completion.
	resp, err := client.Get(strings.TrimRight(base, "/") + "/models")
	if err != nil {
		t.Fatalf("default posture REFUSED the live production LLM gateway %s: %v", base, err)
	}
	defer func() { _ = resp.Body.Close() }()
	t.Logf("F210 live: GET %s/models -> HTTP %d (loopback delivered, no key sent, no completion consumed)",
		base, resp.StatusCode)
	if strings.Contains(resp.Status, "safedial") {
		t.Fatalf("safedial refused the production gateway: %s", resp.Status)
	}
}
