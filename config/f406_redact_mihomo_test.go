package config

import (
	"strings"
	"testing"
)

func TestF406SensitiveKeyRedactsMihomoSecretAndSubscriptionURL(t *testing.T) {
	for _, key := range []string{
		"mihomo_secret",
		"mihomoSecret",
		"MIHOMO_SECRET",
		"subscription_url",
		"subscriptionUrl",
		"SUBSCRIPTION_URL",
		"mihomo_subscription_url",
	} {
		if !sensitiveKey(key) {
			t.Errorf("sensitiveKey(%q) = false, want true", key)
		}
	}

	rawJSON := `{"mihomo_secret":"ctrl-secret-xyz","subscription_url":"https://sub.example.com/dl?token=abc123","mixed_port":17890}`
	gotJSON := RedactJSON([]byte(rawJSON))
	if strings.Contains(gotJSON, "ctrl-secret-xyz") || strings.Contains(gotJSON, "sub.example.com") || strings.Contains(gotJSON, "abc123") {
		t.Fatalf("RedactJSON leaked Mihomo sensitive fields: %s", gotJSON)
	}
	if !strings.Contains(gotJSON, "17890") {
		t.Fatalf("RedactJSON unexpectedly masked non-sensitive mixed_port: %s", gotJSON)
	}

	gotText := RedactText(rawJSON)
	if strings.Contains(gotText, "ctrl-secret-xyz") || strings.Contains(gotText, "sub.example.com") {
		t.Fatalf("RedactText leaked Mihomo sensitive fields: %s", gotText)
	}

	gotQuery := Redact("https://artex.local/api/mihomo?mihomo_secret=sec1&subscription_url=https://sub.example/x")
	if strings.Contains(gotQuery, "sec1") || strings.Contains(gotQuery, "sub.example") {
		t.Fatalf("Redact query leaked Mihomo sensitive params: %s", gotQuery)
	}
}
