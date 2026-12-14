package main

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"net"
	"syscall"

	"github.com/Autumn-27/artex/config"
	"github.com/Autumn-27/artex/db"
	"github.com/jackc/pgx/v5/pgconn"
)

// This file holds the shared "is this launch failure deterministic?" classifier
// behind both ExitStartup decisions in run(): the listener branch and
// server.NewManager.
//
// The policy is deliberately asymmetric. A wrong "transient" verdict costs one
// extra backoff restart of a process that was going to die again anyway; a wrong
// "deterministic" verdict costs permanent downtime, because start.sh / start.bat
// then leave the retry loop and nothing (short of an operator, or the container's
// own restart policy) brings the service back. So the classifier only names
// failure modes it can prove are environment-invariant, and defaults to
// "transient" for everything it does not recognise.

// fatalListenError reports whether a ListenAndServe failure is deterministic —
// the same launch will fail the same way every time — and therefore must NOT be
// retried by the supervisor.
//
// The errno test is deliberately not a string match on err.Error(): the message
// text is localized ("Only one usage of each socket address…" on a Chinese
// Windows) while the errno is stable. The errno *values* are not portable either,
// which is why the table lives in per-GOOS files (listen_errno_unix.go,
// listen_errno_windows.go): a literal Linux number table silently missed macOS,
// where EADDRINUSE is 48 rather than 98.
func fatalListenError(err error) bool {
	// An unparseable/unknown listen address ({AddrError}) can never become valid
	// on a retry either — net.Listen fails before it ever reaches bind(2), so
	// there is no errno to compare and the type check is the only signal.
	var addrErr *net.AddrError
	if errors.As(err, &addrErr) {
		return true
	}
	for _, target := range fatalListenErrnos {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// fatalStartupError reports whether a server.NewManager failure means this launch
// can never succeed, as opposed to "the environment is momentarily not ready".
//
// The distinction is not cosmetic. NewManager's error set mixes both classes:
//
//   - deterministic: os.MkdirAll on the data dir (bad path, read-only volume,
//     permission denied), pgdb.DSN (no database configured at all — see
//     config.PostgresDSN), a schema/seed error the retry loop already gave up on
//     because of a rejected credential or insufficient privilege;
//   - transient: pgdb.Open's ensureDatabase/Ping (PostgreSQL still starting,
//     "connection refused", "FATAL: sorry, too many clients already", an i/o
//     timeout on a flaky network), RecoverFindingRetests,
//     traffic.RecoverHostDeleteStages.
//
// Pre-fix behaviour was log.Fatalf → exit 1, so start.sh's 1→2→4…60s backoff
// relaunched the process and the service healed itself as soon as PostgreSQL came
// back. Mapping *every* NewManager error to ExitStartup(74) turned a routine
// database restart — or a single connection hiccup — into permanent downtime.
// This project hit exactly that shape three times in one session, with PostgreSQL
// dying under shared-memory pressure; with this code the service would have
// needed a human each time.
func fatalStartupError(err error) bool {
	if err == nil {
		return false
	}

	// Transient wins over everything below. The deterministic rules are broader
	// and coarser than the transient ones, so this order is what keeps a later
	// addition on either side from silently turning a self-healing condition into
	// permanent downtime.
	//
	// R82/F144 correction. This comment used to justify the order with three
	// examples — "EACCES on a Unix socket whose directory is still being created,
	// EADDRNOTAVAIL for a host that has not finished coming up, ENOTDIR from a
	// mount that is still settling" — and all three were wrong. None of them is a
	// member of isTransientStartupError; all three are DETERMINISTIC in this very
	// function (EACCES via fs.ErrPermission, ENOTDIR via the explicit entry below).
	//
	// The EADDRNOTAVAIL half was not a harmless slip: ocr batches B3 and B5 each
	// reported it independently as "the startup layer contradicts itself" — the
	// same errno called transient here and fatal in listen_errno_*.go. Measured
	// (F144, this host): that errno is not even an input to this function — it is
	// a bind(2) failure, so it belongs to fatalListenError, which places it with
	// EADDRINUSE as environment-invariant. Every WSAEADDRNOTAVAIL source found was
	// reproducible byte-for-byte on the next launch: an address not configured on
	// the host (192.168.99.99, 203.0.113.7, 10.255.255.1), a subnet or broadcast
	// address (192.168.1.0, 255.255.255.255), and — the shape that looks transient
	// and is not — the stale/APIPA IPv4 of an interface that is DOWN (169.254.x,
	// 198.51.100.36), which still fails after the OS reports that address on that
	// interface. The two classifiers always agreed; only this comment disagreed.
	if isTransientStartupError(err) {
		return false
	}

	// Filesystem errors are deterministic for a given deploy: the data dir is a
	// fixed path derived from the executable, so an invalid, unwritable or
	// corrupt path fails identically on every relaunch.
	//
	// Two exclusions, both deliberate:
	//   - EMFILE/ENFILE: "too many open files" is a per-process resource condition
	//     that a relaunch clears.
	//   - fs.ErrNotExist: os.MkdirAll CREATES the directory, so a ENOENT escaping
	//     it means something odd (a dangling intermediate symlink, a network mount
	//     that is momentarily unavailable) rather than "the path is invalid". Those
	//     are the cases most likely to heal on their own, so they stay transient.
	//
	// fatalFilesystemErrnos carries the per-GOOS additions (R82): on Windows the
	// POSIX ENOSPC/EROFS literals below never match a real MkdirAll failure, so the
	// disk-full and read-only cases need Win32 GetLastError codes instead. See
	// startup_fs_errno_windows.go.
	for _, target := range append([]error{
		fs.ErrPermission, // unwritable data dir / volume mounted read-only for us
		syscall.ENOTDIR,  // a path component is a regular file — never becomes a dir
		syscall.ENOSPC,   // disk full: needs a human, relaunching just spins
		syscall.EROFS,    // read-only filesystem
	}, fatalFilesystemErrnos...) {
		if errors.Is(err, target) {
			return true
		}
	}

	// A rejected credential, a dropped database or a role that cannot run the
	// schema DDL will not fix itself either. Retrying against a wrong password only
	// hides the configuration mistake behind a restart storm.
	if code := pgSQLState(err); code != "" {
		switch code {
		case "28000", "28P01", // invalid_authorization_specification / invalid_password
			"3D000", // invalid_catalog_name: the database does not exist
			"42501": // insufficient_privilege: cannot apply the schema at all
			return true
		}
	}

	// No database configured at all — config.PostgresDSN's error, which NewManager
	// returns verbatim from pgdb.DSN (no wrapping). That error is a plain fmt.Errorf
	// with no sentinel to match on and its text is user-facing Chinese prose, so
	// neither errors.Is nor a substring guess is safe. Instead re-ask the producer
	// and compare the message EXACTLY: both sides are generated by the same function
	// from the same inputs, so a wording change moves both and this test cannot
	// silently rot into a no-op the way a hardcoded substring would.
	//
	// Scope: this only fires when the config really cannot produce a DSN, which is
	// the only way NewManager can return this error at all (DSN resolution happens
	// before Open). Every other error keeps the transient default below.
	if _, _, dsnErr := config.PostgresDSN(); dsnErr != nil && err.Error() == dsnErr.Error() {
		return true
	}

	// Unknown: assume transient. Relaunching a permanently broken process costs log
	// noise and a backoff delay; declaring it permanently dead costs the service
	// until a human notices.
	//
	// Deliberate consequence — the case people ask about: an unrecognised
	// schema-apply failure (syntax error, version incompatibility) keeps the crash
	// code and is retried rather than parked. Here it is genuinely
	// indistinguishable from a failure caused by a connection that dropped mid-DDL,
	// and the second is by far the more common.
	return false
}

// isTransientStartupError matches the connection-level failures NewManager can
// surface while PostgreSQL is restarting, still starting, out of backend slots, or
// briefly unreachable.
//
// The driver chain is pgx/v5 over database/sql, so the underlying error can be a
// syscall.Errno wrapped in *net.OpError (ECONNREFUSED, ETIMEDOUT, ECONNRESET,
// EHOSTUNREACH, ENETUNREACH, EPIPE), a *pgconn.ConnectError, a *pgconn.PgError
// carrying a retryable SQLSTATE, sql.ErrConnDone, or a context deadline.
func isTransientStartupError(err error) bool {
	for _, target := range []error{
		syscall.ECONNREFUSED, // PostgreSQL is down or still starting — the classic case
		syscall.ECONNRESET,
		syscall.ETIMEDOUT,
		syscall.EHOSTUNREACH,
		syscall.ENETUNREACH,
		syscall.ENETDOWN,
		syscall.EPIPE,
		context.DeadlineExceeded,
		context.Canceled,
		io.EOF, // the server closed the connection mid-handshake
		io.ErrUnexpectedEOF,
		sql.ErrConnDone, // database/sql: the pooled connection is already gone
	} {
		if errors.Is(err, target) {
			return true
		}
	}

	// SQLSTATE classes that mean "the database is not ready yet" rather than "you
	// configured something wrong". pgconn surfaces them as *PgError, so errors.As is
	// the stable route — not a message substring match, which would also depend on
	// the server's locale.
	//
	// 55P03 (lock_not_available) is classified explicitly rather than left to
	// fatalStartupError's unknown-is-transient default, which produced the correct
	// outcome by luck — that is R78's finding, and both sides of the argument for
	// and against the repair are recorded here because R82/ocr raised it
	// independently:
	//
	//   - R78 measured the startup path: two processes on the same empty database,
	//     the loser died with `canceling statement due to lock timeout (SQLSTATE
	//     55P03)` because the cluster's lock_timeout=15s cut off its blocking
	//     pg_advisory_lock while the winner was still applying schema.
	//   - F137 then judged that reclassifying 55P03 does NOT raise the success rate
	//     — the fix for that race was F138 (a non-blocking poll, so the loser waits
	//     out the winner instead of being guillotined) — and deliberately left it.
	//   - F138 has landed, so the loser no longer produces 55P03 on the bootstrap
	//     path: withSchemaMigrationLock polls pg_try_advisory_lock, which
	//     lock_timeout cannot cut off, and its own expiry is the named sentinel
	//     matched below.
	//
	// F144 judgement: F137 is right that the *success rate* is already fixed, and
	// that is not what this entry is for. It is here because the previous state was
	// a correct outcome resting on an unrelated fallback, which is fragile —
	// anyone who later tightens the default (the obvious direction, since its
	// comment says a wrong "transient" costs a restart) would turn 55P03 into exit
	// 74 / permanent downtime without touching this file.
	//
	//   - Reachability is NOT limited to the paths F138 covers. 55P03 is the shared
	//     SQLSTATE of "the lock wait hit lock_timeout" and of every NOWAIT form,
	//     and this repo has both: `SELECT pg_advisory_xact_lock(...)` in
	//     db.coordinateWithSchemaMigration, and the FOR UPDATE / SKIP LOCKED row
	//     locks in db/notification*.go, db/finding_traffic.go and db/config.go. Any
	//     of them can carry 55P03 out through server.NewManager's recovery calls.
	//   - Direction: the two classifiers cannot disagree about it. "Transient"
	//     makes fatalStartupError return false, which is already what it returned
	//     for 55P03 before this line, so the exit code is unchanged and no existing
	//     behaviour moves. It also aligns this file with db/retry.go, whose
	//     reasoning is "a 55P03 from a lock_timeout expiry is transient
	//     contention": one SQLSTATE must not mean "retry" at runtime and "give up"
	//     at startup, and db/retry.go reserves its *non-retryable* 55P03 judgement
	//     for its schema-bootstrap entry point, not for the SQLSTATE as a whole.
	if code := pgSQLState(err); code != "" {
		switch {
		case len(code) >= 2 && code[:2] == "08": // connection_exception (08000/08001/08003/08006…)
			return true
		case code == "57P03", // cannot_connect_now: the server is still starting up
			code == "53300", // too_many_connections: "FATAL: sorry, too many clients already"
			code == "53400", // configuration_limit_exceeded
			code == "40001", // serialization_failure (retryable by definition)
			code == "40P01", // deadlock_detected (same class db.WithDeadlockRetry retries)
			code == "55P03": // lock_not_available: a lock_timeout expiry (rationale above)
			return true
		}
	}

	// F138: the schema-bootstrap advisory lock could not be taken within its budget
	// because another process is still initializing this database. The wait itself
	// has already been spent by the time this surfaces, but the condition is
	// "somebody else is doing the work" — the sibling will finish and release the
	// lock, so a relaunch succeeds.
	//
	// Named explicitly rather than left to the unknown-is-transient default in
	// fatalStartupError, because leaning on that fallback is exactly what R78
	// flagged about 55P03: the outcome was right, but for a reason unrelated to
	// the policy stated elsewhere in the tree. This keeps the intent legible.
	// (55P03 itself is now named in the SQLSTATE set above, so the two halves of
	// the same condition — "lost the bootstrap race" — are classified side by
	// side instead of one being explicit and the other incidental.)
	// errors.Is, not equality: the error crosses fmt.Errorf("%w") boundaries in
	// pgdb.Open and server.NewManager before reaching this classifier.
	if errors.Is(err, db.ErrSchemaMigrationTimeout) {
		return true
	}

	return false
}

// pgSQLState extracts PostgreSQL's five-character SQLSTATE from an error chain.
// Returns "" when the error did not come from the server (a pure network or
// filesystem failure), which is how the callers distinguish "the server said no"
// from "we never reached the server".
func pgSQLState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr != nil {
		return pgErr.Code
	}
	return ""
}
