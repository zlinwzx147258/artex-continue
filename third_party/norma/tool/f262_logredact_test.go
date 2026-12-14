package tool

// F262/R317 — truncForLog wrote UNSANITIZED raw model input to stderr.
//
// F255 made bashPermissions fail closed on unparseable JSON and, for
// observability, echoed the offending bytes to stderr. That turned a size bound
// into a disclosure: a malformed tool call is the input MOST likely to contain a
// credential, because the common cause is a truncated stream — the model was
// mid-way through emitting `{"command":"curl -H 'Authorization: Bearer sk-...'"`.
// A 200-byte cap limits how much leaks, not whether it leaks.
//
// RED before the fix: the secret appears verbatim in the log line.
// GREEN after: the key stays (so an operator knows what it was), the value does not.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/permission"
)

// TestF262TruncForLogRedactsSecrets is ⑥ RED/GREEN: the log line keeps its
// diagnostic value and loses the credential.
func TestF262TruncForLogRedactsSecrets(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		keep []string // substrings that must survive
		gone []string // substrings that must NOT appear
	}{
		{
			name: "malformed_json_with_api_key",
			raw:  `{"command":"curl https://api.example.com","api_key":"sk-live-9f3ab7c21d4e5f60`,
			keep: []string{"api_key", "curl"},
			gone: []string{"sk-live-9f3ab7c21d4e5f60"},
		},
		{
			name: "truncated_authorization_header",
			raw:  `{"command":"curl -H 'Authorization: Bearer ` + "sk-" + `proj-AAAABBBBCCCCDDDD`,
			keep: []string{"Authorization"},
			gone: []string{"sk-" + "proj-AAAABBBBCCCCDDDD"},
		},
		{
			name: "password_equals",
			raw:  `{"command":"mysql -u root --password=Hunter2SuperSecret`,
			keep: []string{"mysql"},
			gone: []string{"Hunter2SuperSecret"},
		},
		{
			name: "token_json_colon",
			raw:  `{"token": "` + "ghp" + `_0123456789abcdefghijklmnopqrstuvwxyz", "x":}`,
			keep: []string{"token"},
			gone: []string{"ghp" + "_0123456789abcdefghijklmnopqrstuvwxyz"},
		},
		{
			name: "client_secret_camel",
			raw:  `{"clientSecret":"abcdef0123456789","cmd":}`,
			keep: []string{"clientSecret"},
			gone: []string{"abcdef0123456789"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := truncForLog([]byte(tc.raw))
			for _, want := range tc.keep {
				if !strings.Contains(got, want) {
					t.Fatalf("redaction destroyed the diagnostic key %q; got %q", want, got)
				}
			}
			for _, secret := range tc.gone {
				if strings.Contains(got, secret) {
					t.Fatalf("F262: secret %q written to stderr verbatim; got %q", secret, got)
				}
			}
			if !strings.Contains(got, redactedSecret) {
				t.Fatalf("expected a %s marker; got %q", redactedSecret, got)
			}
		})
	}
}

// TestF262TruncForLogStillBoundedAndSingleLine is the reverse constraint: the
// fix must not turn the log line into a dump (the old size bound still holds) and
// must not let model output forge extra log records.
func TestF262TruncForLogStillBoundedAndSingleLine(t *testing.T) {
	long := `{"command":"echo ` + strings.Repeat("A", 500) + `"}`
	got := truncForLog([]byte(long))
	if len(got) > 200+len("... (truncated)")+16 {
		t.Fatalf("length bound lost: %d bytes", len(got))
	}
	if !strings.Contains(got, "truncated") {
		t.Fatalf("expected the truncation marker; got %q", got)
	}
	if strings.ContainsAny(got, "\r\n") {
		t.Fatalf("newline survived: model output could forge a log line; got %q", got)
	}
	// An ordinary, non-credential payload must pass through unredacted.
	if got := truncForLog([]byte(`{"command":"ls -la /tmp"}`)); got != `{"command":"ls -la /tmp"}` {
		t.Fatalf("ordinary input was altered: %q", got)
	}
}

// TestF262BashPermissionsStillFailsClosed is the compatibility check: F255's
// verdict must not change while the logging is hardened.
func TestF262BashPermissionsStillFailsClosed(t *testing.T) {
	bash := NewBash()
	d := bash.CheckPermissions(context.Background(),
		json.RawMessage(`{"api_key":"sk-live-should-not-leak","command":"rm -rf /`), permission.Context{})
	if d.Behavior != permission.Deny {
		t.Fatalf("malformed input must still be DENIED, got %v", d.Behavior)
	}
	// And a well-formed destructive command is still denied on its own merits.
	d = bash.CheckPermissions(context.Background(),
		json.RawMessage(`{"command":"rm -rf /"}`), permission.Context{})
	if d.Behavior != permission.Deny {
		t.Fatalf("well-formed destructive command must still be DENIED, got %v", d.Behavior)
	}
}
