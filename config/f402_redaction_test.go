package config

import (
	"strings"
	"testing"
)

// TestF402RedactTextNestedAndEscapedJSON covers B-19:
//   - sensitive JSON keys with object/array values in text mode must not leak
//     values after the first whitespace/comma;
//   - escaped JSON embedded inside a non-sensitive string value must also be redacted.
func TestF402RedactTextNestedAndEscapedJSON(t *testing.T) {
	const secret = "sk-f402-SECRET-VALUE"
	cases := []struct {
		name string
		in   string
		keep string
	}{
		{
			name: "sensitive key object value",
			in:   `[log] {"api_key": {"value": "` + secret + `"}, "status": 200}`,
			keep: `"status": 200`,
		},
		{
			name: "sensitive key array value",
			in:   `[log] {"api_keys": ["first-` + secret + `", "second-` + secret + `"], "ok": true}`,
			keep: `"ok": true`,
		},
		{
			name: "sensitive key deeply nested object",
			in:   `{"credentials": {"nested": {"token": "` + secret + `", "arr": ["a}", "b]"]}}, "id": 7}`,
			keep: `"id": 7`,
		},
		{
			name: "truncated sensitive object",
			in:   `[log] {"api_key": {"value": "` + secret + `", "extra": "more`,
			keep: `"api_key"`,
		},
		{
			name: "escaped JSON inside non-sensitive error string",
			in:   `{"error":"{\"api_key\":\"` + secret + `\",\"note\":\"keepme\"}"}`,
			keep: `keepme`,
		},
		{
			name: "escaped JSON nested object inside non-sensitive string",
			in:   `{"error":"{\"api_key\":{\"value\":\"` + secret + `\"}}","code":500}`,
			keep: `"code":500`,
		},
		{
			name: "truncated standalone escaped JSON",
			in:   `err={\"api_key\":\"` + secret + `\"`,
			keep: `err=`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactText(tc.in)
			if strings.Contains(got, secret) {
				t.Fatalf("RedactText leaked secret:\n in  = %s\n got = %s", tc.in, got)
			}
			if !strings.Contains(got, RedactedMask) {
				t.Fatalf("RedactText missing mask:\n in  = %s\n got = %s", tc.in, got)
			}
			if tc.keep != "" && !strings.Contains(got, tc.keep) {
				t.Fatalf("RedactText dropped non-sensitive context %q:\n got = %s", tc.keep, got)
			}
			// Idempotence.
			if twice := RedactText(got); twice != got {
				t.Fatalf("RedactText not idempotent:\n once  = %s\n twice = %s", got, twice)
			}
		})
	}
}

// TestF402RedactDSNUserinfoWithAtAndSpace covers B-19 DSN password leaks.
func TestF402RedactDSNUserinfoWithAtAndSpace(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		want     string
		mustHide []string
	}{
		{
			name:     "password containing @",
			in:       "postgres://user:p@ssword@db.example.com:5432/artex",
			want:     "postgres://user:" + RedactedMask + "@db.example.com:5432/artex",
			mustHide: []string{"p@ssword", "ssword"},
		},
		{
			name:     "password containing multiple @",
			in:       "postgres://user:a@b@c@host/db",
			want:     "postgres://user:" + RedactedMask + "@host/db",
			mustHide: []string{"a@b@c", "b@c"},
		},
		{
			name:     "password containing space",
			in:       "postgres://user:my secret pass@db.example.com:5432/artex",
			want:     "postgres://user:" + RedactedMask + "@db.example.com:5432/artex",
			mustHide: []string{"my secret", "secret", "pass"},
		},
		{
			name:     "DSN followed by unrelated email in log line",
			in:       "connect postgres://user:s3cret@host/db failed, contact admin@example.com",
			want:     "connect postgres://user:" + RedactedMask + "@host/db failed, contact admin@example.com",
			mustHide: []string{"s3cret"},
		},
		{
			name:     "host:port without userinfo followed by email stays intact",
			in:       "dial postgres://host:5432 contact admin@example.com",
			want:     "dial postgres://host:5432 contact admin@example.com",
			mustHide: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactText(tc.in)
			if got != tc.want {
				t.Fatalf("RedactText(%q) =\n  %q\nwant:\n  %q", tc.in, got, tc.want)
			}
			for _, h := range tc.mustHide {
				if strings.Contains(got, h) {
					t.Fatalf("secret fragment %q leaked in %q", h, got)
				}
			}
			if got2 := Redact(tc.in); tc.mustHide != nil {
				for _, h := range tc.mustHide {
					if strings.Contains(got2, h) {
						t.Fatalf("Redact(%q) leaked %q in %q", tc.in, h, got2)
					}
				}
			}
		})
	}
}

// TestF402RedactKeywordSyncedTerms covers B-19 missing keyword terms in redactKeywordPattern.
func TestF402RedactKeywordSyncedTerms(t *testing.T) {
	const secret = "s3cret-f402-val"
	keys := []string{
		"auth_keys", "auth-keys", "authkeys",
		"password_hash", "password-hash", "db_password_hash",
		"passwd_hash", "pw_hash", "pw-hash", "pwhash",
		"cookie", "cookies", "session_cookie",
	}
	for _, k := range keys {
		in := k + "=" + secret
		if !redactKeywordMayMatch(in) {
			t.Errorf("redactKeywordMayMatch(%q) = false, want true", in)
		}
		got := RedactText(in)
		if strings.Contains(got, secret) {
			t.Errorf("RedactText(%q) = %q, secret leaked", in, got)
		}
		if !strings.Contains(got, k+"="+RedactedMask) {
			t.Errorf("RedactText(%q) = %q, want %s=%s", in, got, k, RedactedMask)
		}
	}
}
