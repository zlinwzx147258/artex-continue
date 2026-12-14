package db

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"
)

// F138 · pinning search_path on the DSN.
//
// The failure this pins (R78 §3 / F137): every unqualified statement in
// db/schema.sql and every `'x'::regclass` guard only works while the ambient
// search_path resolves to public first. An `ALTER ROLE … SET search_path =
// pg_catalog` (or the ALTER DATABASE / PgBouncer equivalent) is invisible to this
// repo and made the FIRST statement of the bundle die with
//
//	ERROR: permission denied to create "pg_catalog.companies_id_seq"
//
// and startup fail outright. These tests are policy-level: no database needed.

func f138OptionsOf(t *testing.T, dsn string) url.Values {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("result is not a valid URL: %v", err)
	}
	return u.Query()
}

// TestF138WithSearchPathPinsTheSchemaSchema pins the exact value: "public" and
// nothing else.
//
// The negative half is the point. Writing "public, pg_catalog" looks more
// explicit and is a real regression: PostgreSQL searches pg_catalog *before* the
// path when it is not named, so naming it last demotes it and lets a same-named
// function in public shadow the catalog. Measured on the R78 cluster:
// search_path='public' → pg_catalog.upper() wins; 'public, pg_catalog' → a
// public.upper() wins. Naming only the DDL target avoids changing how every
// expression in the application resolves.
func TestF138WithSearchPathPinsTheSchemaSchema(t *testing.T) {
	got, hint := withSearchPath("postgres://artex@127.0.0.1:5432/artex?sslmode=disable", schemaSearchPath)
	if hint != "" {
		t.Fatalf("unexpected hint: %s", hint)
	}
	q := f138OptionsOf(t, got)
	opt := q.Get("options")
	if !strings.Contains(opt, "search_path=public") {
		t.Fatalf("options=%q does not pin search_path", opt)
	}
	if schemaSearchPath != "public" {
		t.Fatalf("schemaSearchPath=%q — must be exactly \"public\"; naming pg_catalog would "+
			"demote it from implicit-first to explicitly-last and change function resolution "+
			"for the whole application", schemaSearchPath)
	}
	if strings.Contains(opt, "pg_catalog") {
		t.Fatalf("options=%q names pg_catalog — that is the regression described above", opt)
	}
	// The rewrite must not cost any unrelated connection parameter.
	if ssl := q.Get("sslmode"); ssl != "disable" {
		t.Fatalf("sslmode was dropped/changed: %q", q)
	}
}

// TestF138WithSearchPathComposesWithApplicationName guards the ordering in Open:
// the two DSN rewrites must compose. Applying the second one to the *original*
// DSN instead of the tagged one would silently drop application_name — the exact
// regression that would undo F51 and leave every backend unattributable in
// pg_stat_activity.
func TestF138WithSearchPathComposesWithApplicationName(t *testing.T) {
	const raw = "postgres://artex@127.0.0.1:5432/artex?sslmode=disable"
	tagged, hint := withApplicationName(raw, "artex/f138test")
	if hint != "" {
		t.Fatalf("withApplicationName hint: %s", hint)
	}
	final, hint := withSearchPath(tagged, schemaSearchPath)
	if hint != "" {
		t.Fatalf("withSearchPath hint: %s", hint)
	}
	q := f138OptionsOf(t, final)
	if app := q.Get("application_name"); app != "artex/f138test" {
		t.Fatalf("application_name=%q, want it preserved through both rewrites", app)
	}
	if !strings.Contains(q.Get("options"), "search_path=public") {
		t.Fatalf("search_path lost: %q", q)
	}
}

// TestF138WithSearchPathPreservesExistingOptions covers the merge rule: `options`
// is a command line the server splits on spaces, so an unrelated -c setting must
// be kept and the new one appended as its own token.
func TestF138WithSearchPathPreservesExistingOptions(t *testing.T) {
	got, hint := withSearchPath(
		"postgres://artex@127.0.0.1:5432/artex?sslmode=disable&options=-c+statement_timeout%3D30000",
		schemaSearchPath)
	if hint != "" {
		t.Fatalf("unexpected hint: %s", hint)
	}
	opt := f138OptionsOf(t, got).Get("options")
	if !strings.Contains(opt, "statement_timeout=30000") {
		t.Fatalf("existing -c option dropped: %q", opt)
	}
	if !strings.Contains(opt, "search_path=public") {
		t.Fatalf("search_path not appended: %q", opt)
	}
	// Two settings must be two tokens, or the server reads one mangled value.
	if strings.Count(opt, "-c ") != 2 {
		t.Fatalf("options=%q: two settings must appear as two \"-c \" tokens", opt)
	}
}

// TestF138WithSearchPathIsIdempotentAndRespectsTheCaller: re-applying must not
// stack a second -c, and a DSN that deliberately sets search_path is left alone
// (reported, not overridden) rather than silently forced back to public.
func TestF138WithSearchPathIsIdempotentAndRespectsTheCaller(t *testing.T) {
	once, _ := withSearchPath("postgres://artex@127.0.0.1:5432/artex?sslmode=disable", schemaSearchPath)
	twice, hint := withSearchPath(once, schemaSearchPath)
	if hint == "" {
		t.Fatal("re-applying must report that the DSN already sets search_path")
	}
	if twice != once {
		t.Fatalf("re-apply changed the DSN:\n once=%s\ntwice=%s", once, twice)
	}

	const explicit = "postgres://artex@127.0.0.1:5432/artex?sslmode=disable&options=-c+search_path%3Dmyschema"
	got, hint := withSearchPath(explicit, schemaSearchPath)
	if hint == "" {
		t.Fatal("an explicit search_path must be reported, not silently overridden")
	}
	if got != explicit {
		t.Fatalf("explicit DSN was rewritten to %q", got)
	}
}

// TestF138WithSearchPathLeavesNonURLDSNsAlone matches withApplicationName's
// contract: keyword/value connection strings are out of scope, so they are
// returned untouched with a hint rather than half-rewritten into something the
// driver rejects.
func TestF138WithSearchPathLeavesNonURLDSNsAlone(t *testing.T) {
	const kv = "host=127.0.0.1 user=artex dbname=artex"
	got, hint := withSearchPath(kv, schemaSearchPath)
	if hint == "" {
		t.Fatal("want a hint explaining why search_path was not pinned")
	}
	if got != kv {
		t.Fatalf("keyword/value DSN rewritten to %q", got)
	}
	if got, hint := withSearchPath(kv, ""); hint != "" || got != kv {
		t.Fatalf("empty search_path must be a no-op, got (%q, %q)", got, hint)
	}
}

// TestF138PinnedSearchPathReachesEveryConnection is the red→green proof against a
// real server: it takes the DSN Open would use and shows that *every* connection
// the pool hands out reports search_path=public — including connections created
// after the pool has recycled its first one.
//
// Scope note (deliberate, and worth being explicit about): this proves the pin is
// applied per-connection by the server, which is the property a session-level
// `SET` would fail. It does NOT simulate ambient role/database injection, because
// the only ways to do that on a shared cluster are `ALTER ROLE` (cluster-wide, and
// it would follow the role into the production database and every test package) or
// `ALTER DATABASE` (shared with concurrently running sibling packages). Mutating
// that state from a test would be a worse bug than the one being fixed. The
// ambient-override direction was instead verified out-of-band against a
// purpose-built scratch database: with the role/database carrying
// `search_path=pg_catalog`, a connection whose DSN pins `-c search_path=public`
// still reports "public", and Open on that database succeeds where the unfixed
// build failed with `permission denied to create "pg_catalog.companies_id_seq"`.
func TestF138PinnedSearchPathReachesEveryConnection(t *testing.T) {
	ctx := context.Background()
	dsn := testDSN(t)

	// Exactly the rewrite Open performs, on the configured DSN.
	pinned, hint := withSearchPath(dsn, schemaSearchPath)
	if hint != "" {
		f178DBUnavailableNoErr(t, "DSN is not URL-shaped: "+hint)
	}
	sqlDB, err := sql.Open("pgx", pinned)
	if err != nil {
		t.Skipf("sql.Open: %v", err)
	}
	defer sqlDB.Close()
	if err := sqlDB.PingContext(ctx); err != nil {
		f178DBUnavailable(t, err)
	}

	// Three sessions held simultaneously: a first-connection-only trick passes a
	// single-session check and leaves later connections on the ambient path, which
	// is the state this pin exists to prevent.
	conns := make([]*sql.Conn, 0, 3)
	for i := 0; i < 3; i++ {
		c, err := sqlDB.Conn(ctx)
		if err != nil {
			t.Fatalf("conn#%d: %v", i, err)
		}
		conns = append(conns, c)
	}
	for i, c := range conns {
		var sp string
		if err := c.QueryRowContext(ctx, `SHOW search_path`).Scan(&sp); err != nil {
			t.Fatalf("conn#%d SHOW search_path: %v", i, err)
		}
		if !strings.Contains(sp, "public") || strings.Contains(sp, "pg_catalog") {
			t.Fatalf("conn#%d search_path=%q, want it pinned to public", i, sp)
		}
	}
	for _, c := range conns {
		_ = c.Close()
	}

	// Also verify a connection acquired later — after the idle pool has been
	// drained — still carries the pin. This is what a one-shot `SET` cannot do.
	sqlDB.SetMaxIdleConns(0)
	var later string
	if err := sqlDB.QueryRowContext(ctx, `SHOW search_path`).Scan(&later); err != nil {
		t.Fatalf("recycled connection: %v", err)
	}
	if !strings.Contains(later, "public") || strings.Contains(later, "pg_catalog") {
		t.Fatalf("recycled connection search_path=%q, want public — a session-level SET "+
			"would be lost here", later)
	}
}

// TestF138SchemaMigrationLockTimesOutRatherThanWaitingForever pins the bounded
// side of the poll loop: a holder that never releases must produce an error, not
// an infinite wait. Uses a second session holding the same advisory key.
func TestF138SchemaMigrationLockTimesOut(t *testing.T) {
	ctx := context.Background()
	dsn := testDSN(t)

	d, _, _ := testSetup(t)
	defer d.Close()

	// Hold the key on another session for the whole test.
	blocker, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Skipf("sql.Open: %v", err)
	}
	defer blocker.Close()
	bc, err := blocker.Conn(ctx)
	if err != nil {
		t.Skipf("cannot pin blocker session: %v", err)
	}
	defer bc.Close()
	if _, err := bc.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, schemaMigrationLockKey); err != nil {
		t.Skipf("cannot take the advisory lock: %v", err)
	}
	defer bc.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`) //nolint:errcheck

	// Shrink the budget via the injectable core so the test does not wait out the
	// production four minutes. The production values are asserted separately below.
	ran := false
	start := time.Now()
	err = withSchemaMigrationLockWithin(ctx, d.DB, 600*time.Millisecond, 50*time.Millisecond,
		func(*sql.Conn) error { ran = true; return nil })
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("acquired a lock another session holds — the timeout path never ran")
	}
	if !errors.Is(err, ErrSchemaMigrationTimeout) {
		t.Fatalf("err=%v, want it to wrap ErrSchemaMigrationTimeout so the startup classifier "+
			"can treat 'another process is initializing' as transient", err)
	}
	if ran {
		t.Fatal("action ran without holding the lock")
	}
	if elapsed < 500*time.Millisecond {
		t.Fatalf("gave up after %s — the poll did not retry within the budget", elapsed)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("took %s to give up on a %s budget — the bound is not being honoured",
			elapsed, 600*time.Millisecond)
	}
	t.Logf("bounded give-up after %s wrapping ErrSchemaMigrationTimeout: %v", elapsed, err)
}

// TestF138SchemaMigrationLockWaitsForReleaseThenRuns is the positive half of the
// poll loop, and the property the whole fix turns on: a caller that loses the race
// must WAIT for the holder and then run the action itself — not give up, and not
// skip the work.
//
// This is what distinguishes the F138 design from "the loser skips DDL". A skipper
// has to prove the schema is ready before it queries; a waiter does not, because it
// runs the same idempotent bundle. The test pins all three consequences: the action
// runs exactly once, it runs only AFTER the holder released, and the lock is
// genuinely released at the end so a later process can bootstrap normally.
func TestF138SchemaMigrationLockWaitsForReleaseThenRuns(t *testing.T) {
	ctx := context.Background()

	d, _, _ := testSetup(t)
	defer d.Close()

	blocker, err := sql.Open("pgx", testDSN(t))
	if err != nil {
		t.Skipf("sql.Open: %v", err)
	}
	defer blocker.Close()
	bc, err := blocker.Conn(ctx)
	if err != nil {
		t.Skipf("cannot pin blocker session: %v", err)
	}
	defer bc.Close()
	if _, err := bc.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, schemaMigrationLockKey); err != nil {
		t.Skipf("cannot take the advisory lock: %v", err)
	}

	const holdFor = 1500 * time.Millisecond
	released := make(chan struct{})
	go func() {
		defer close(released)
		time.Sleep(holdFor)
		_, _ = bc.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, schemaMigrationLockKey)
	}()

	ran := 0
	var ranAt time.Time
	start := time.Now()
	err = withSchemaMigrationLockWithin(ctx, d.DB, 60*time.Second, 100*time.Millisecond,
		func(*sql.Conn) error { ran++; ranAt = time.Now(); return nil })
	if err != nil {
		t.Fatalf("waiting out a %s hold within a 60s budget failed: %v", holdFor, err)
	}
	<-released

	if ran != 1 {
		t.Fatalf("action ran %d times, want exactly 1 — the bootstrap must run once, "+
			"under the lock, and never be skipped", ran)
	}
	if since := ranAt.Sub(start); since < holdFor {
		t.Fatalf("action ran %s after start, i.e. before the %s holder released — the lock "+
			"was not actually held", since, holdFor)
	}
	t.Logf("waited %s for the holder, then ran the bootstrap once", ranAt.Sub(start))

	// The lock must be free again, or every later process would stall until the
	// budget expired and then fail.
	var free bool
	if err := bc.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, schemaMigrationLockKey).Scan(&free); err != nil {
		t.Fatalf("probing the released lock: %v", err)
	}
	if !free {
		t.Fatal("the lock was still held after the action returned — start-up would " +
			"serialize behind a lock nobody releases")
	}
	_, _ = bc.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, schemaMigrationLockKey) //nolint:errcheck
}

// TestF138SchemaMigrationLockBudgetOutlivesAColdBootstrap asserts the constants
// against the measurement that motivated them. A cold bootstrap of an empty
// database measured 25s-155s on this host; the previous blocking wait died at the
// cluster's lock_timeout=15s, i.e. inside that window. The budget must exceed it
// comfortably, and the poll must be fine-grained enough that a released lock is
// noticed promptly (the waiter then re-runs the *idempotent* bundle, which costs
// ~0.8s on a migrated database).
func TestF138SchemaMigrationLockBudgetOutlivesAColdBootstrap(t *testing.T) {
	const previousBlocker = 15 * time.Second // cluster lock_timeout that broke the old wait
	const measuredColdBootstrap = 155 * time.Second

	if schemaMigrationWaitBudget <= previousBlocker {
		t.Fatalf("wait budget %s is not longer than the %s lock_timeout that produced the "+
			"R78 55P03 failure", schemaMigrationWaitBudget, previousBlocker)
	}
	if schemaMigrationWaitBudget < measuredColdBootstrap {
		t.Fatalf("wait budget %s is shorter than the measured cold bootstrap %s",
			schemaMigrationWaitBudget, measuredColdBootstrap)
	}
	if schemaMigrationPollInterval <= 0 || schemaMigrationPollInterval >= schemaMigrationWaitBudget {
		t.Fatalf("poll interval %s is not a sane fraction of the %s budget",
			schemaMigrationPollInterval, schemaMigrationWaitBudget)
	}
}
