package db

import (
	"strings"
	"testing"
)

// TestUTF8Clean covers the shared cleaner directly. NUL is *valid* UTF-8, so
// strings.ToValidUTF8 alone leaves it in place while PostgreSQL still rejects it
// (SQLSTATE 22021) — the two cases must stay distinguishable.
func TestUTF8Clean(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"plain", "acme security", "acme security"},
		{"chinese", "京ICP备12345678号-1", "京ICP备12345678号-1"},
		{"empty", "", ""},
		{"nul in middle", "acme\x00security", "acmesecurity"},
		{"nul only", "\x00\x00", ""},
		{"multiple nuls", "a\x00b\x00c", "abc"},
		{"leading nul", "\x00leading", "leading"},
		{"trailing nul", "trailing\x00", "trailing"},
		{"invalid utf8 only", "bad\xe5frag", "bad\uFFFDfrag"},
		{"nul and invalid utf8", "nul\x00and\xe5bad", "nuland\uFFFDbad"},
		{"truncated multibyte", "中文\xe4\xb8", "中文\uFFFD"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := utf8Clean(tc.in); got != tc.want {
				t.Errorf("utf8Clean(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestUTF8CleanLeavesValidTextByteIdentical guards the regression that matters
// most: text with no NUL and valid UTF-8 must pass through untouched.
func TestUTF8CleanLeavesValidTextByteIdentical(t *testing.T) {
	for _, s := range []string{
		"example.com",
		"acme security ltd",
		"京ICP备12345678号-1",
		"emoji 🙈 and 中文 mixed",
		"tabs\tnewlines\nand \"quotes\" 'single' \\backslash",
		"",
	} {
		if got := utf8Clean(s); got != s {
			t.Errorf("utf8Clean(%q) = %q, want unchanged", s, got)
		}
	}
}

// TestCompanyScopeAcceptsNulValue is the defect regression test: a scope value
// carrying a NUL used to fail the INSERT with
// `invalid byte sequence for encoding "UTF8": 0x00 (SQLSTATE 22021)` and the
// rule was lost (the caller only saw it in a returned error list). It must now
// be stored with the NUL stripped.
func TestCompanyScopeAcceptsNulValue(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	defer d.Close()
	cs := d.Companies()

	id, _, err := cs.UpsertCompany("F50 NUL Scope", "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupCompany(d, id)

	added, _, invalid, errs := cs.AddScopeInputs(id, []ScopeInput{
		{Value: "f50-clean.example.com"},
		{Value: "acme\x00security"},
	}, "f50 reason\x00with nul")
	for _, e := range errs {
		if strings.Contains(e, "invalid byte sequence") {
			t.Fatalf("scope write still failed on encoding: %v", errs)
		}
	}
	if added != 2 || invalid != 0 {
		t.Fatalf("added=%d invalid=%d errs=%v, want 2/0", added, invalid, errs)
	}

	rows, err := cs.GetScope(id)
	if err != nil {
		t.Fatal(err)
	}
	var keyword, domain bool
	for _, r := range rows {
		if strings.ContainsRune(r.Value, 0) || strings.ContainsRune(r.Raw, 0) {
			t.Fatalf("stored scope row still carries NUL: %+v", r)
		}
		switch {
		case r.Kind == "keyword" && r.Value == "acmesecurity":
			keyword = true
		case r.Kind == "domain" && r.Domain == "f50-clean.example.com":
			domain = true
		}
	}
	if !keyword {
		t.Fatalf("NUL-carrying keyword was not stored; rows=%+v", rows)
	}
	if !domain {
		t.Fatalf("clean domain line was lost; rows=%+v", rows)
	}
}

// TestUpsertCompanyAcceptsNulName covers the same failure on the companies table.
func TestUpsertCompanyAcceptsNulName(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	defer d.Close()
	cs := d.Companies()

	id, _, err := cs.UpsertCompany("F50 NUL Co \x00 Ltd", "")
	if err != nil {
		t.Fatalf("UpsertCompany with NUL: %v", err)
	}
	defer cleanupCompany(d, id)

	c, err := cs.GetCompany(id)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(c.Name, 0) {
		t.Fatalf("stored company name still has NUL: %q", c.Name)
	}
	if c.Name != "F50 NUL Co  Ltd" {
		t.Fatalf("company name = %q, want NUL stripped", c.Name)
	}
}

// TestInsertLogAcceptsNulText pins the highest-volume production failure: the
// log sink inserts arbitrary fmt/log output, so a captured body carrying NUL or
// truncated UTF-8 must not drop the log line.
func TestInsertLogAcceptsNulText(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	defer d.Close()

	id, err := d.InsertLog("info", "f50", "payload\x00with nul\xe5fragment")
	if err != nil {
		t.Fatalf("InsertLog with NUL: %v", err)
	}
	defer d.Exec(`DELETE FROM server_logs WHERE id = $1`, id)

	var text string
	if err := d.QueryRow(`SELECT text FROM server_logs WHERE id = $1`, id).Scan(&text); err != nil {
		t.Fatal(err)
	}
	if text != "payloadwith nul\uFFFDfragment" {
		t.Fatalf("stored log text = %q", text)
	}
}
