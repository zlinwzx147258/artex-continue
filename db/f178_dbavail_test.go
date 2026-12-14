package db

import (
	"errors"
	"os"
	"strings"
	"testing"
)

// F178 · the db package's counterpart to server's f169DBUnavailable.
//
// R117 found that "PostgreSQL is not usable" was answered two opposite ways across
// the test tree. server/ got a single helper (f169DBUnavailable); db/ and agent/
// kept the older inline `if err != nil { t.Skipf("postgres unavailable (%v)", err) }`
// boilerplate next to a handful of sites that still read
//
//	d, err := Open(testDSN(t)); if err != nil { t.Fatal(err) }
//
// which turns a transient connect refusal into a FAIL while every neighbouring test
// skips. That is the R111 condition (PG 18.7 refuses TCP for a fraction of a second
// at a time, `error code 487`), and the verdict must not depend on which block an
// author copied.
//
// The repo already chose the policy — skip by default, FAIL when
// ARTEX_REQUIRE_TEST_DB=1 (db/testmain_test.go, F108). This helper is only that
// policy, applied at the call site.
//
// Unlike server/f169_dbavail_test.go it does NOT try to classify the error: the
// existing db/ convention already treats "Open failed" as "postgres unavailable"
// (see testSetup, testDSN's callers), and a classifier that sniffed message text
// would be the localized-string trap F169 documented. Keep this dumb and consistent.
//
// It ALWAYS terminates, so callers keep their existing shape and need no `return`.
func f178DBUnavailable(t *testing.T, err error) {
	t.Helper()
	f108SkipCounter.Add(1)
	if v := strings.TrimSpace(os.Getenv("ARTEX_REQUIRE_TEST_DB")); v == "1" || strings.EqualFold(v, "true") {
		t.Fatalf("postgres unavailable (%v) — ARTEX_REQUIRE_TEST_DB is set, so this is a failure "+
			"instead of a skip (严格模式下不接受环境不可用)", err)
	}
	t.Skipf("postgres unavailable (%v) — 环境瞬时不可达（R111 实测秒级拒连，PG 未重启）；"+
		"设 ARTEX_REQUIRE_TEST_DB=1 可让本情形判失败", err)
}

// f178DBUnavailableNoErr is f178DBUnavailable for call sites that reached "there is
// no database" through a nil return rather than a held error value (R185). Keeping one
// policy means such sites must answer the strict switch identically; before this they
// called a bare t.Skip and stayed green under ARTEX_REQUIRE_TEST_DB=1.
func f178DBUnavailableNoErr(t *testing.T, detail string) {
	t.Helper()
	f178DBUnavailable(t, errors.New(detail))
}
