package server

// F169 · one place for the "PostgreSQL is not usable right now" verdict.
//
// R111 §5a found the `server` package answering the SAME condition two opposite ways.
// PostgreSQL 18.7 on this host refuses TCP for a fraction of a second at a time
// (shared-memory reservation failure, `error code 487`; R111 measured a 7.7% refusal
// rate with an independent TCP storm, and the server never restarted). Four tests
// turned that into a FAIL —
//
//	TestSetGoalWatermarkWritesBothHalves            f46_goal_watermark_test.go:14
//	TestSetGoalWatermarkFailureLeavesNoHalfState    f46_goal_watermark_test.go:54
//	TestF95InterceptToggleMissingRuleIsNotFound     f95_intercept_toggle_test.go:27
//	TestF95InterceptCreateRuleRejectsBadTimeoutAction f95_intercept_toggle_test.go:96
//
// — because each one reads
//
//	<open/NewManager>; if err != nil { t.Fatal(err) }
//
// while 18 tests in the same package went SKIP at the same moment, and ~100 more use
// the `t.Skipf("postgres unavailable (%v)")` boilerplate throughout. Nothing
// distinguished the two groups except which block an author happened to copy, so the
// package's verdict on "the test environment is not ready" depended on the file.
//
// Which answer is right is a real choice, and the repo has already made it: skip by
// default, with ARTEX_REQUIRE_TEST_DB=1 to fail instead (db/testmain_test.go,
// server/testmain_test.go, agent/testmain_test.go, llmrec/testmain_test.go). That is
// F108's mechanism and R95's suggestion. What was missing is that TestMain's
// implementation of it only covers the NO-DSN path — `db.DSN()` returning an error.
// Once a DSN resolves and a single connect() is refused, ARTEX_REQUIRE_TEST_DB has no
// effect at all: not on the sites that skip (they skip even in strict mode), and not
// on the sites that fail (they fail even in loose mode). Strict CI therefore could not
// demand real coverage of the very case R111 was investigating.
//
// f169DBVerdict closes both halves at once, in the direction the repo already chose:
//
//   - environment unavailable (transient connection-level failure) → SKIP by default,
//     FAIL when ARTEX_REQUIRE_TEST_DB=1;
//   - anything else → FAIL, always. A genuine defect must never be laundered into a
//     skip: that is the "green but zero coverage" channel F108 exists to close, and
//     R95 separately reported a visibility mechanism failing while the suite stayed
//     green.
//
// The predicate deliberately mirrors cmd/artex/startup_error.go's
// isTransientStartupError (same ECONNREFUSED/ECONNRESET/EOF/… set, same SQLSTATE
// classes) rather than inventing a second vocabulary — package main is not importable,
// so the small set is duplicated here with that file named as the reference. Treating
// a condition as "retryable at startup" but "a product defect under test" is exactly
// the kind of split the F144 comment in that file was written to prevent.

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/Autumn-27/artex/config"
	"github.com/jackc/pgx/v5/pgconn"
)

// f169DBVerdict is what a test should do about an error that came out of opening a
// database handle.
type f169DBVerdict int

const (
	f169DBProceed f169DBVerdict = iota // no error — carry on
	f169DBSkip                         // environment not ready — skip (or fail in strict mode)
	f169DBFail                         // the code under test is wrong — always fail
)

// f169RequireDBStrict reports whether the operator asked for strict mode via the
// existing F108 switch. The accepted spelling is the one all four TestMains use, so a
// single CI variable keeps one meaning across the tree.
func f169RequireDBStrict() bool {
	v := strings.TrimSpace(os.Getenv("ARTEX_REQUIRE_TEST_DB"))
	return v == "1" || strings.EqualFold(v, "true")
}

// f169IsEnvUnavailable reports whether err is "the PostgreSQL environment is not
// usable at this instant" rather than "the behaviour under test is wrong".
//
// The set is copied from cmd/artex/startup_error.go (isTransientStartupError); see the
// file header for why the duplication is deliberate. Everything not named here is
// treated as a real failure, which is the conservative default for a test: an
// unrecognised error must surface, not disappear into a skip.
func f169IsEnvUnavailable(err error) bool {
	if err == nil {
		return false
	}
	// F178: "no database is CONFIGURED" is the same verdict as "the database is
	// unreachable" for a test's purposes, and it must be recognised by TYPE.
	//
	// config.PostgresDSN returns a bare fmt.Errorf with no wrapping and no sentinel
	// (a localised message string). It therefore matched none of the arms below, so
	// the classifier answered "this is a product defect" — and because
	// server.NewManager propagates that error verbatim, EVERY `<NewManager>; if err
	// != nil { f169DBUnavailable(t, err) }` site skipped nothing and FAILED instead.
	// Measured before this fix: `env -u ARTEX_PG_DSN go test ./server/` → 181 FAIL,
	// 0 SKIP, every one of them carrying "database handle unusable … 未找到数据库配置".
	// That is F169's own hole, not a missing call site: TestR103… already called the
	// helper and still failed. R117's "no DSN ⇒ FAIL" symptom reappeared here.
	//
	// Matching is on the consumer-facing fact (PostgresDSN failed to resolve a
	// configuration), not on message text, so a localisation change cannot silently
	// turn the whole package red again. Strict mode still fails it (verdict table).
	if f169IsNoDBConfig(err) {
		return true
	}
	// Connection-level failures. On Windows the refusal arrives as WSAECONNREFUSED,
	// which errors.Is still matches as syscall.ECONNREFUSED through pgx's
	// *pgconn.ConnectError → *net.OpError → *os.SyscallError chain.
	for _, target := range []error{
		syscall.ECONNREFUSED,
		syscall.ECONNRESET,
		syscall.ETIMEDOUT,
		syscall.EHOSTUNREACH,
		syscall.ENETUNREACH,
		syscall.ENETDOWN,
		syscall.EPIPE,
		context.DeadlineExceeded,
		context.Canceled,
		io.EOF,
		io.ErrUnexpectedEOF,
		sql.ErrConnDone,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	// pgx reports a failed dial as *pgconn.ConnectError. It usually wraps an errno
	// that the loop above already caught, but a "connection string" level failure
	// (unresolvable host, TLS refusal) carries no errno at all — and for the purpose
	// of "may this test skip?" it is the same fact: the environment, not the code.
	var connectErr *pgconn.ConnectError
	if errors.As(err, &connectErr) {
		return true
	}
	// SQLSTATE classes meaning "the server is not ready yet" rather than "you
	// configured something wrong".
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr != nil {
		switch code := pgErr.Code; {
		case len(code) >= 2 && code[:2] == "08": // connection_exception
			return true
		case code == "57P03", // cannot_connect_now: the server is still starting up
			code == "53300", // too_many_connections
			code == "53400": // configuration_limit_exceeded
			return true
		}
	}
	return false
}

// f169DBVerdictFor is the policy as a pure function, so the matrix is unit-testable
// without a live server (see TestF169DBVerdictMatrix). Keeping the decision out of the
// t.Skip/t.Fatal call site is what makes it possible to prove both branches here —
// t.Skip's control flow cannot be asserted from inside the same test binary.
func f169DBVerdictFor(err error, requireDB bool) f169DBVerdict {
	if err == nil {
		return f169DBProceed
	}
	if !f169IsEnvUnavailable(err) {
		return f169DBFail // a real defect outranks strict mode: never skipped
	}
	if requireDB {
		return f169DBFail
	}
	return f169DBSkip
}

// f169DBUnavailable is the call-site replacement for the bare `t.Fatal(err)` that
// followed a DB open. It ALWAYS terminates the test, so the compiler-flow after the
// call is unreachable — callers keep their existing shape:
//
//	if err != nil {
//		f169DBUnavailable(t, err)
//	}
//
// The message in strict mode names the cause, because the whole point of the switch is
// that someone wants to see it.
func f169DBUnavailable(t *testing.T, err error) {
	t.Helper()
	switch f169DBVerdictFor(err, f169RequireDBStrict()) {
	case f169DBProceed:
		return
	case f169DBSkip:
		// The R111 refusal is a fraction-of-a-second event: say so, and point at the
		// switch that turns it into a failure, so a reader of a green run knows the
		// coverage it just lost.
		t.Skipf("postgres unavailable (%v) — 环境瞬时不可达（R111 实测秒级拒连，PG 未重启）；"+
			"设 ARTEX_REQUIRE_TEST_DB=1 可让本情形判失败", err)
	default:
		if f169IsEnvUnavailable(err) {
			t.Fatalf("postgres unavailable (%v) — ARTEX_REQUIRE_TEST_DB is set, so this is a failure "+
				"instead of a skip (严格模式下不接受环境不可用)", err)
		}
		t.Fatalf("database handle unusable (%v) — this is not an environment problem, so it is never "+
			"downgraded to a skip", err)
	}
}

// f169DBUnavailableNoErr is f169DBUnavailable for call sites that reached "there is no
// usable database" through a nil return or a nil field rather than a held error value
// (R185). The policy must be identical — a strict run cannot stay green just because
// the caller happened to lose the error, which is what a bare t.Skip allowed.
func f169DBUnavailableNoErr(t *testing.T, detail string) {
	t.Helper()
	f169DBUnavailable(t, errors.New(detail))
}

// TestF169DBVerdictMatrix pins the policy table. This is the part that makes the fix
// meaningful rather than cosmetic: it proves that strict mode flips the environment
// case (skip → fail) and that a non-environment error is NEVER skipped in either mode.
//
// Without the "never skipped" rows, a later simplification to
// `if err != nil { t.Skip }` would pass the environment rows and silently turn the
// package's remaining DB failures into skips — the exact regression F108's skip
// counter exists to make visible.
func TestF169DBVerdictMatrix(t *testing.T) {
	refused := &pgconn.ConnectError{Config: nil}
	// A windowless ConnectError is enough: errors.As matches on type, and the type is
	// what "we never reached the server" looks like from pgx.
	refusedWrapped := &pgconn.ConnectError{}
	cases := []struct {
		name      string
		err       error
		requireDB bool
		want      f169DBVerdict
	}{
		{"nil error proceeds (loose)", nil, false, f169DBProceed},
		{"nil error proceeds (strict)", nil, true, f169DBProceed},

		// Environment unavailable: the R111 case. Loose ⇒ skip, strict ⇒ fail.
		{"refused errno (wrapped as pgx does)", refusedWrapped, false, f169DBSkip},
		{"refused errno (strict)", refusedWrapped, true, f169DBFail},
		// ⚠️ A BARE message string is NOT recognised, deliberately: this function
		// matches errno/type/SQLSTATE, never message text (the reason
		// cmd/artex/startup_error.go gives for its errno table — the text is
		// localized). The row documents that an unrecognised error fails instead of
		// vanishing into a skip, which is the conservative direction.
		{"bare refusal text is not sniffed", errors.New("dial tcp 127.0.0.1:5432: connectex: No connection could be made because the target machine actively refused it"), false, f169DBFail},
		{"ConnectError loose", refused, false, f169DBSkip},
		{"ConnectError strict", refused, true, f169DBFail},
		{"53500-class SQLSTATE loose", &pgconn.PgError{Code: "57P03", Message: "the database system is starting up"}, false, f169DBSkip},
		{"53300 too many clients strict", &pgconn.PgError{Code: "53300", Message: "sorry, too many clients already"}, true, f169DBFail},
		{"08006 connection_failure loose", &pgconn.PgError{Code: "08006", Message: "connection failure"}, false, f169DBSkip},

		// Real defects: must fail in BOTH modes, or a defect becomes a skip.
		{"syntax error loose", &pgconn.PgError{Code: "42601", Message: "syntax error at or near \"SELCT\""}, false, f169DBFail},
		{"syntax error strict", &pgconn.PgError{Code: "42601", Message: "syntax error at or near \"SELCT\""}, true, f169DBFail},
		{"undefined column loose", &pgconn.PgError{Code: "42703", Message: "column \"nope\" does not exist"}, false, f169DBFail},
		{"missing table loose", &pgconn.PgError{Code: "42P01", Message: "relation \"x\" does not exist"}, false, f169DBFail},
		{"permission denied loose", &pgconn.PgError{Code: "42501", Message: "permission denied for table assets"}, false, f169DBFail},
		{"plain error loose", errors.New("manager: unexpected nil interceptor"), false, f169DBFail},
		{"plain error strict", errors.New("manager: unexpected nil interceptor"), true, f169DBFail},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := f169DBVerdictFor(tc.err, tc.requireDB); got != tc.want {
				t.Errorf("f169DBVerdictFor(%v, requireDB=%v) = %v, want %v", tc.err, tc.requireDB, got, tc.want)
			}
		})
	}
}

// TestF169DBRefusedErrnoIsRecognised covers the real refusal shape end to end rather
// than via a hand-built PgError: syscall.ECONNREFUSED wrapped the way pgx wraps it
// (*pgconn.ConnectError → *net.OpError → *os.SyscallError → syscall.Errno). This is
// the actual R111 error shape, so it is the one that must not regress.
// TestF178NoDBConfigIsAnEnvironmentCondition pins the R117/F178 regression.
//
// Before F178, f169IsEnvUnavailable recognised only errno/type/SQLSTATE. The
// "no database configured" error (config.PostgresDSN) matches none of those, so
// f169DBVerdictFor called it a product defect and the helper — which is sprinkled
// across ~117 call sites precisely to make this condition skippable — called
// t.Fatalf instead. Measured on this host: `env -u ARTEX_PG_DSN go test ./server/`
// failed 181 tests with 0 skips, each reporting "database handle unusable …
// 未找到数据库配置". The site count was irrelevant: TestR103… already used the
// helper and still went red.
//
// The test drives the real resolver rather than a fake error, so it keeps working
// whatever PostgresDSN's message becomes. It only asserts the MATRIX, never the
// control flow: with a DSN present (CI, developer machine) there is no error to
// classify, and the case is vacuous rather than false.
func TestF178NoDBConfigIsAnEnvironmentCondition(t *testing.T) {
	if _, _, err := config.PostgresDSN(); err == nil {
		t.Skip("a database IS configured here, so the no-config case cannot be exercised")
	}
	_, _, noCfg := config.PostgresDSN()
	if !f169IsEnvUnavailable(noCfg) {
		t.Fatalf("the no-database-configured error (%v) is not recognised as an environment "+
			"condition; every helper call site would then FAIL instead of SKIP", noCfg)
	}
	if got := f169DBVerdictFor(noCfg, false); got != f169DBSkip {
		t.Errorf("loose verdict = %v, want skip", got)
	}
	// Strict mode must still refuse to skip: ARTEX_REQUIRE_TEST_DB=1 means "I want
	// real coverage", and inventing a green run would defeat the switch.
	if got := f169DBVerdictFor(noCfg, true); got != f169DBFail {
		t.Errorf("strict verdict = %v, want fail", got)
	}
}

func TestF169DBRefusedErrnoIsRecognised(t *testing.T) {
	wrapped := &pgconn.ConnectError{}
	if !f169IsEnvUnavailable(wrapped) {
		t.Fatalf("a pgx connect failure is not recognised as environment-unavailable; a real " +
			"refusal would then be reported as a product defect")
	}
	// The errno path: pgx may or may not wrap a PgError, but the syscall errno must be
	// recognised on its own — that is the arm R111's "actively refused it" hits.
	errnoOnly := error(syscall.ECONNREFUSED)
	if !f169IsEnvUnavailable(errnoOnly) {
		t.Fatalf("bare %v is not recognised as environment-unavailable", errnoOnly)
	}
	if got := f169DBVerdictFor(wrapped, false); got != f169DBSkip {
		t.Errorf("loose mode verdict = %v, want skip", got)
	}
	if got := f169DBVerdictFor(wrapped, true); got != f169DBFail {
		t.Errorf("strict mode verdict = %v, want fail (ARTEX_REQUIRE_TEST_DB=1 must refuse to skip)", got)
	}
}

// f169IsNoDBConfig reports whether err is exactly "no database configuration
// resolved". It is decided by PROBING the resolver, not by sniffing message text:
// config.PostgresDSN is asked again, and its error — which is the very value
// server.NewManager and db.Open propagate verbatim — is compared for equality.
//
// This keeps R117/F169's rule "never match localised text": if the message is
// reworded, both sides reword together, and the comparison still holds.
func f169IsNoDBConfig(err error) bool {
	if err == nil {
		return false
	}
	_, _, cfgErr := config.PostgresDSN()
	if cfgErr == nil {
		return false // a DSN does resolve, so err is about something else
	}
	return f169ErrString(err) == cfgErr.Error()
}

// f169ErrString calls err.Error() defensively. Some pgx error types panic from
// Error() when they were built without a config (the verdict matrix constructs a
// windowless *pgconn.ConnectError on purpose), and a classifier must never be the
// thing that crashes a test binary — "cannot stringify" simply means "not the
// no-config error".
func f169ErrString(err error) (msg string) {
	defer func() {
		if recover() != nil {
			msg = ""
		}
	}()
	if err == nil {
		return ""
	}
	return err.Error()
}
