package agent

import (
	"os"
	"strings"
	"testing"
)

// F178 · the agent package's counterpart to server's f169DBUnavailable.
//
// R117 found "PostgreSQL is not usable" answered two opposite ways. This package
// already has testDB (insert_assets_test.go) doing the right thing, but five tests
// open the handle inline:
//
//	dsn, _, err := db.DSN(); if err != nil { t.Skip(...) }
//	d, err := db.Open(dsn);  if err != nil { t.Fatal(err) }   ← the gap
//
// The DSN-skip above only covers "nothing is configured". Once a DSN resolves and a
// single connect is refused — R111 measured PG 18.7 refusing TCP for a fraction of a
// second at a time, `error code 487` — t.Fatal turns a transient environment event
// into a red build while neighbouring tests skip. Same condition, opposite verdict,
// decided only by which block an author copied.
//
// The repo already chose the policy: skip by default, FAIL when
// ARTEX_REQUIRE_TEST_DB=1 (agent/testmain_test.go, F108). This helper is that policy
// at the call site, identical in shape to server/f169_dbavail_test.go so the two
// packages no longer disagree.
//
// It ALWAYS terminates, so callers keep their existing shape and need no `return`.
func f178DBUnavailable(t *testing.T, err error) {
	t.Helper()
	if v := strings.TrimSpace(os.Getenv("ARTEX_REQUIRE_TEST_DB")); v == "1" || strings.EqualFold(v, "true") {
		t.Fatalf("postgres unavailable (%v) — ARTEX_REQUIRE_TEST_DB is set, so this is a failure "+
			"instead of a skip (严格模式下不接受环境不可用)", err)
	}
	t.Skipf("postgres unavailable (%v) — 环境瞬时不可达（R111 实测秒级拒连，PG 未重启）；"+
		"设 ARTEX_REQUIRE_TEST_DB=1 可让本情形判失败", err)
}
