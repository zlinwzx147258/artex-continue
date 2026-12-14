package notify

import "testing"

// TestF402MaskConfigSkipsEmptyOptionalSecrets verifies W-33:
// empty optional secret values ("", {}, nil) must NOT be masked into "__masked__",
// while non-empty secrets remain masked and MaskedValue("") stays unchanged.
func TestF402MaskConfigSkipsEmptyOptionalSecrets(t *testing.T) {
	// MaskedValue("") invariant must remain untouched (TestMaskedValueShortSecretGivesNoHint).
	if got := MaskedValue(""); got != MaskedPrefix {
		t.Fatalf("MaskedValue(\"\") = %q, want %q", got, MaskedPrefix)
	}

	// Webhook with empty headers ({}) and non-empty url.
	whCfg := map[string]any{
		"url":     "https://hooks.example.com/notify",
		"headers": map[string]any{},
	}
	maskedWH := MaskConfig(KindWebhook, whCfg)
	if hdrs, ok := maskedWH["headers"].(map[string]any); !ok || len(hdrs) != 0 {
		t.Fatalf("empty headers map should stay empty map, got %#v", maskedWH["headers"])
	}
	if got, _ := maskedWH["url"].(string); !IsMasked(got) {
		t.Fatalf("non-empty webhook url must be masked, got %#v", maskedWH["url"])
	}

	// Non-empty webhook headers must still be masked.
	whNonEmpty := map[string]any{
		"url":     "https://hooks.example.com/notify",
		"headers": map[string]any{"Authorization": "Bearer secret-token"},
	}
	maskedNonEmpty := MaskConfig(KindWebhook, whNonEmpty)
	if got, _ := maskedNonEmpty["headers"].(string); !IsMasked(got) {
		t.Fatalf("non-empty headers must be masked, got %#v", maskedNonEmpty["headers"])
	}

	// DingTalk with empty optional secret and non-empty webhook.
	dtCfg := map[string]any{
		"webhook": "https://oapi.dingtalk.com/robot/send?access_token=abcdef123456",
		"secret":  "   ",
	}
	maskedDT := MaskConfig(KindDingTalk, dtCfg)
	if got, _ := maskedDT["secret"].(string); got != "" {
		t.Fatalf("blank dingtalk secret should stay \"\", got %q", got)
	}
	if got, _ := maskedDT["webhook"].(string); !IsMasked(got) {
		t.Fatalf("dingtalk webhook must stay masked, got %q", got)
	}

	// Email with empty optional password must stay "" so editing SMTP host does not fail 400.
	emailCfg := map[string]any{
		"host":     "smtp.old.example",
		"port":     float64(25),
		"password": "",
	}
	maskedEmail := MaskConfig(KindEmail, emailCfg)
	if got, _ := maskedEmail["password"].(string); got != "" {
		t.Fatalf("empty email password should stay \"\", got %q", got)
	}
	updated, err := PrepareConfigUpdate(KindEmail, emailCfg, map[string]any{
		"host":     "smtp.new.example",
		"port":     float64(25),
		"password": maskedEmail["password"],
	})
	if err != nil {
		t.Fatalf("PrepareConfigUpdate should allow host change when password was empty, got err: %v", err)
	}
	if updated["host"] != "smtp.new.example" {
		t.Fatalf("expected updated host, got %#v", updated["host"])
	}
}
