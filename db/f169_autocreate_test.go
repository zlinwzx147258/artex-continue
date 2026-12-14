package db

// F169 · regression net for ensureDatabase's fail-closed branch (F158).
//
// R111 §7 found F158 shipped with no tests at all: `grep -rn "AutoCreateDatabase|
// ARTEX_PG_AUTO_CREATE" --include=*_test.go` matched nothing in the whole tree. F158
// is the change that made a mistyped `dbname` an ERROR instead of a silent
// `CREATE DATABASE`, and it routes that error through cmd/artex/startup_error.go to
// exit 74 (permanent downtime) rather than to the restart loop — so the blast radius
// of an unnoticed regression is large in both directions:
//
//   - regression to the OLD behaviour (create unconditionally) ⇒ a typo boots a
//     brand-new empty database and the operator's real data "disappears" — the
//     original F158 bug;
//   - regression to "always error" ⇒ a legitimate first-time bootstrap can never
//     come up, and the operator has no way to opt in.
//
// This file drives the REAL function (`ensureDatabase`, same package) against a DSN
// whose dbname cannot exist, and asserts the observable postcondition in the catalog
// (pg_database), not just the return value. Asserting only on the error would let a
// "returns an error but created the database anyway" bug through, which is precisely
// the half of the contract that matters.
//
// ⚠️ Self-cleaning: every database this file creates is dropped from t.Cleanup, and
// the cleanup is registered BEFORE the admin handle's own close (cleanups are LIFO,
// so registering the drop first makes it run LAST — the F161 lesson; a `defer
// admin.Close()` would otherwise shut the pool before the DROP ran and the database
// would leak into the next run).

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// f169AbsentDB is the database name this file drives ensureDatabase against. It is
// namespaced (f169-) so a leftover is instantly recognisable, and F161's purge
// convention already covers names of this shape.
const f169AbsentDB = "artex_f169_absent"

// f169DSNFor rewrites the configured test DSN to point at another database name,
// preserving host/port/credentials. Returns the DSN and the admin (maintenance
// database) DSN.
func f169DSNFor(t *testing.T, dbName string) (dsn, adminDSN string) {
	t.Helper()
	base, _, err := DSN()
	if err != nil {
		f178DBUnavailable(t, err)
	}
	if f52IsProductionDSN(base) {
		t.Skip("DSN points at the production database — this test creates and drops databases, refusing to run")
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" {
		f178DBUnavailable(t, err)
	}
	u.Path = "/" + dbName
	dsn = u.String()
	u.Path = "/postgres"
	adminDSN = u.String()
	return dsn, adminDSN
}

// f169DBExists reports whether dbName is present in pg_database. It reads the
// catalog over its own connection to the maintenance database, with a
// statement_timeout — the dev cluster is shared and a hung probe here would wedge
// the whole package (and its suite advisory lock) rather than fail.
func f169DBExists(t *testing.T, adminDSN, dbName string) bool {
	t.Helper()
	admin, err := sql.Open("pgx", adminDSN)
	if err != nil {
		t.Fatalf("open maintenance database: %v", err)
	}
	defer admin.Close()
	ctx, cancel := f169Ctx(t)
	defer cancel()
	if _, err := admin.ExecContext(ctx, `SET statement_timeout = '10s'`); err != nil {
		t.Fatalf("set statement_timeout: %v", err)
	}
	var exists bool
	if err := admin.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, dbName).Scan(&exists); err != nil {
		t.Fatalf("query pg_database for %q: %v", dbName, err)
	}
	return exists
}

// f169DropDB removes a database this file created, plus any connection still on it.
// WITH (FORCE) needs PG13+; the fallback path terminates backends explicitly so the
// drop cannot fail on a stray pooled handle.
func f169DropDB(t *testing.T, adminDSN, dbName string) {
	t.Helper()
	admin, err := sql.Open("pgx", adminDSN)
	if err != nil {
		t.Logf("F169 cleanup: cannot open maintenance database (%v) — %s may be left behind", err, dbName)
		return
	}
	defer admin.Close()
	ctx, cancel := f169Ctx(t)
	defer cancel()
	_, _ = admin.ExecContext(ctx, `SET statement_timeout = '30s'`)
	if _, err := admin.ExecContext(ctx, `DROP DATABASE IF EXISTS "`+dbName+`" WITH (FORCE)`); err == nil {
		return
	} else {
		t.Logf("F169 cleanup: DROP … WITH (FORCE) failed (%v); terminating backends and retrying", err)
	}
	_, _ = admin.ExecContext(ctx,
		`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, dbName)
	if _, err := admin.ExecContext(ctx, `DROP DATABASE IF EXISTS "`+dbName+`"`); err != nil {
		t.Logf("F169 cleanup: could not drop %s (%v) — **残留**，请手工 DROP", dbName, err)
	}
}

// f169Cleanup registers the drop for dbName and guarantees a clean starting state.
//
// Registered via t.Cleanup (not defer) for the LIFO reason in the file header, and it
// drops BEFORE the test body as well, so a database left behind by an earlier killed
// run cannot make the "must not create" assertion read as "already existed".
func f169Cleanup(t *testing.T, adminDSN, dbName string) {
	t.Helper()
	t.Cleanup(func() { f169DropDB(t, adminDSN, dbName) })
	f169DropDB(t, adminDSN, dbName)
	if f169DBExists(t, adminDSN, dbName) {
		t.Fatalf("precondition: %s still exists before the test body", dbName)
	}
}

// f169ConfigFile writes a config.json and points ARTEX_CONFIG at it.
func f169ConfigFile(t *testing.T, body string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTEX_CONFIG", path)
}

// f169SQLState extracts the SQLSTATE from an error chain, mirroring what
// cmd/artex/startup_error.go (pgSQLState) does — that classifier is what turns this
// error into exit 74, so the code is part of the contract, not an implementation
// detail. Kept local because package db must not import cmd/artex.
func f169SQLState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr != nil {
		return pgErr.Code
	}
	return ""
}

// =====================================================================
// The failure path: default is fail-closed
// =====================================================================

// TestF169EnsureDatabaseRefusesToCreateByDefault is the headline regression for F158:
// with no opt-in, an absent database must produce an error AND must not be created.
//
// Both halves are asserted. The error alone is not the contract — "created it, then
// complained" satisfies a return-value-only test while being the exact data-loss
// bug F158 exists to prevent.
func TestF169EnsureDatabaseRefusesToCreateByDefault(t *testing.T) {
	dsn, adminDSN := f169DSNFor(t, f169AbsentDB)
	// Neither opt-in present: env blank (see the config-package tests for what blank
	// means) and a config file that does not mention auto_create.
	t.Setenv("ARTEX_PG_AUTO_CREATE", "")
	f169ConfigFile(t, `{"database":{"auto_create":false}}`)
	f169Cleanup(t, adminDSN, f169AbsentDB)

	err := ensureDatabase(dsn)
	if err == nil {
		t.Fatalf("ensureDatabase(%s) = nil with auto_create off — a mistyped dbname would boot against a "+
			"brand-new empty database (the F158 defect)", f169AbsentDB)
	}
	// The failure must be recognisable as "the database does not exist", because that
	// is the SQLSTATE cmd/artex/startup_error.go maps to ExitStartup(74). An error of
	// the wrong class would be retried forever by the supervisor instead — the
	// failure mode F108's classifier exists to prevent.
	if got := f169SQLState(err); got != "3D000" {
		t.Errorf("ensureDatabase error SQLSTATE = %q, want 3D000 (invalid_catalog_name); "+
			"any other code is not classified as a deterministic startup failure and the "+
			"supervisor would restart-loop instead of stopping. err = %v", got, err)
	}
	// The diagnostic must name the database and both ways to opt in: the two
	// indistinguishable causes (typo vs first deploy) are only separable by the
	// operator, who has to be told without reading the source.
	if !strings.Contains(err.Error(), f169AbsentDB) {
		t.Errorf("error does not name the missing database %q: %v", f169AbsentDB, err)
	}
	if !strings.Contains(err.Error(), "ARTEX_PG_AUTO_CREATE") || !strings.Contains(err.Error(), "auto_create") {
		t.Errorf("error does not tell the operator how to opt in (both the env var and the config key "+
			"must be named): %v", err)
	}
	// Postcondition, read from the catalog: nothing was created.
	if f169DBExists(t, adminDSN, f169AbsentDB) {
		t.Fatalf("ensureDatabase created %s while refusing to — the refusal must be total, "+
			"not just reported", f169AbsentDB)
	}
}

// TestF169EnsureDatabaseRefusesWithBlankEnv also covers the "env set to blank"
// form, because a deployment template emitting `ARTEX_PG_AUTO_CREATE=` is common and
// must not be read as an opt-in.
func TestF169EnsureDatabaseRefusesWithBlankEnv(t *testing.T) {
	dsn, adminDSN := f169DSNFor(t, f169AbsentDB)
	t.Setenv("ARTEX_PG_AUTO_CREATE", "")
	f169Cleanup(t, adminDSN, f169AbsentDB)

	if err := ensureDatabase(dsn); err == nil {
		t.Fatal("ensureDatabase = nil with a blank ARTEX_PG_AUTO_CREATE and no config opt-in")
	}
	if f169DBExists(t, adminDSN, f169AbsentDB) {
		t.Fatalf("ensureDatabase created %s on a blank env var", f169AbsentDB)
	}
}

// TestF169EnsureDatabaseRefusesGarbageEnvValues pins the boundary values R111 asked
// about explicitly. Each of these is a plausible thing for a human or a template to
// write while MEANING "not set", and every one of them must be read as false:
// "yes"/"on" because a lenient parser would accept them (and the doc says only
// "1"/"true" are truthy), "0"/"false" as the explicit negatives, and the junk values
// because an unparseable value must never switch creation ON.
func TestF169EnsureDatabaseRefusesGarbageEnvValues(t *testing.T) {
	for _, raw := range []string{"0", "false", "no", "off", "yes", "on", "y", "t", "2", "垃圾", "TRUE1"} {
		t.Run("env="+raw, func(t *testing.T) {
			dsn, adminDSN := f169DSNFor(t, f169AbsentDB)
			t.Setenv("ARTEX_PG_AUTO_CREATE", raw)
			f169Cleanup(t, adminDSN, f169AbsentDB)

			if err := ensureDatabase(dsn); err == nil {
				t.Fatalf("ensureDatabase = nil for ARTEX_PG_AUTO_CREATE=%q; only \"1\"/\"true\" opt in", raw)
			}
			if f169DBExists(t, adminDSN, f169AbsentDB) {
				t.Fatalf("ARTEX_PG_AUTO_CREATE=%q created %s — a non-truthy value must not opt in", raw, f169AbsentDB)
			}
		})
	}
}

// =====================================================================
// The opt-in path: creation still works when explicitly requested
// =====================================================================

// TestF169EnsureDatabaseCreatesWhenEnvOptedIn is the green half. Without it, a
// regression that hard-wires "never create" would satisfy every fail-closed test
// above while making a first-time bootstrap impossible.
func TestF169EnsureDatabaseCreatesWhenEnvOptedIn(t *testing.T) {
	dsn, adminDSN := f169DSNFor(t, f169AbsentDB)
	t.Setenv("ARTEX_PG_AUTO_CREATE", "1")
	f169Cleanup(t, adminDSN, f169AbsentDB)

	if err := ensureDatabase(dsn); err != nil {
		t.Fatalf("ensureDatabase with ARTEX_PG_AUTO_CREATE=1 = %v, want nil — an explicit opt-in must create", err)
	}
	if !f169DBExists(t, adminDSN, f169AbsentDB) {
		t.Fatalf("ARTEX_PG_AUTO_CREATE=1 returned nil but %s does not exist", f169AbsentDB)
	}
}

// TestF169EnsureDatabaseCreatesWhenConfigOptedIn covers the config-file opt-in, i.e.
// the second documented way in. Same postcondition.
func TestF169EnsureDatabaseCreatesWhenConfigOptedIn(t *testing.T) {
	dsn, adminDSN := f169DSNFor(t, f169AbsentDB)
	t.Setenv("ARTEX_PG_AUTO_CREATE", "")
	f169ConfigFile(t, `{"database":{"auto_create":true}}`)
	f169Cleanup(t, adminDSN, f169AbsentDB)

	if err := ensureDatabase(dsn); err != nil {
		t.Fatalf("ensureDatabase with database.auto_create=true = %v, want nil — the config opt-in must create", err)
	}
	if !f169DBExists(t, adminDSN, f169AbsentDB) {
		t.Fatalf("database.auto_create=true returned nil but %s does not exist", f169AbsentDB)
	}
}

// TestF169EnsureDatabaseEnvOffBeatsConfigOn proves the previous favourable state of a
// database does not require the opt-in: an EXISTING database is always fine, so the
// fail-closed branch cannot break normal restarts. This is the "must not break the
// running deployment" direction, and it is cheap to forget when adding a gate.
func TestF169EnsureDatabaseExistingDatabaseNeedsNoOptIn(t *testing.T) {
	// The configured test database itself: it exists and nothing opts in.
	base, _, err := DSN()
	if err != nil {
		f178DBUnavailable(t, err)
	}
	if f52IsProductionDSN(base) {
		t.Skip("DSN points at the production database — refusing to touch it")
	}
	t.Setenv("ARTEX_PG_AUTO_CREATE", "")
	f169ConfigFile(t, `{"database":{"auto_create":false}}`)

	if err := ensureDatabase(base); err != nil {
		t.Fatalf("ensureDatabase on an EXISTING database = %v, want nil — the fail-closed branch must only "+
			"fire for an absent database, otherwise every normal restart stops with exit 74", err)
	}
}

// TestF169EnsureDatabaseSkipsMaintenanceAndEmptyNames pins the two early returns that
// keep the gate from misfiring on DSNs it has no business touching. `postgres` always
// exists, and an empty dbname means the DSN did not name a database at all (the
// caller's own error path handles that); neither may be turned into a fail-closed
// startup failure by this function.
func TestF169EnsureDatabaseSkipsMaintenanceAndEmptyNames(t *testing.T) {
	base, _, err := DSN()
	if err != nil {
		f178DBUnavailable(t, err)
	}
	if f52IsProductionDSN(base) {
		t.Skip("DSN points at the production database — refusing to touch it")
	}
	u, err := url.Parse(base)
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Setenv("ARTEX_PG_AUTO_CREATE", "")
	f169ConfigFile(t, `{"database":{"auto_create":false}}`)

	for _, name := range []string{"postgres", ""} {
		t.Run("dbname="+name, func(t *testing.T) {
			v := *u
			v.Path = "/" + name
			if err := ensureDatabase(v.String()); err != nil {
				t.Errorf("ensureDatabase(dbname=%q) = %v, want nil (this function must not gate the "+
					"maintenance database or an unnamed DSN)", name, err)
			}
		})
	}
}

// =====================================================================
// Cross-check with the startup classifier's exit-code contract
// =====================================================================

// TestF169AbsentDatabaseErrorIsClassifiableAsStartupFailure pins the LINK between this
// function and the supervisor. cmd/artex/startup_error.go maps SQLSTATE 3D000 to
// ExitStartup(74), i.e. "do not restart"; if ensureDatabase ever returns this
// condition as a plain fmt.Errorf (losing the PgError), the supervisor goes back to
// restart-looping against a permanent misconfiguration — visibly different behaviour,
// and nothing else in the tree would catch it.
//
// The classifier itself is tested in cmd/artex; what is asserted here is only that the
// error leaving THIS function still carries the code that classifier keys on.
func TestF169AbsentDatabaseErrorIsClassifiableAsStartupFailure(t *testing.T) {
	dsn, adminDSN := f169DSNFor(t, f169AbsentDB)
	t.Setenv("ARTEX_PG_AUTO_CREATE", "")
	f169ConfigFile(t, `{"database":{"auto_create":false}}`)
	f169Cleanup(t, adminDSN, f169AbsentDB)

	err := ensureDatabase(dsn)
	if err == nil {
		t.Fatal("expected a fail-closed error")
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("ensureDatabase error is not a *pgconn.PgError, so pgSQLState() in "+
			"cmd/artex/startup_error.go cannot classify it and the supervisor will restart-loop "+
			"instead of exiting %d: %v", 74, err)
	}
	if pgErr.Code != "3D000" {
		t.Fatalf("PgError.Code = %q, want 3D000", pgErr.Code)
	}
	if pgErr.Severity != "FATAL" {
		t.Errorf("PgError.Severity = %q, want FATAL (the startup path treats a missing database as fatal)", pgErr.Severity)
	}
}

// f169Ctx keeps every catalog probe in this file bounded. The dev cluster serves
// other agents' suites concurrently and has been observed refusing connections in
// bursts under shared-memory pressure (R111 measured a 7.7% refusal rate), so an
// unbounded probe would hang the package — and, because TestMain holds the suite
// advisory lock, would eventually stall every other package too — rather than report.
func f169Ctx(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithTimeout(context.Background(), 30*time.Second)
}
