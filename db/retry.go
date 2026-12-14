package db

import (
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// This file holds the single, shared contention retry loop. It exists because
// the PostgreSQL error was being handled in two unrelated places (the startup
// schema bootstrap and the task-category writers) with separately written retry
// loops. Both now run through withDeadlockRetry below: applySchemaWithRetry
// (db/db.go) keeps its longer schema-specific delays,
// withTaskCategoryDeadlockRetry (db/task_categories.go) its shorter runtime
// ones. What is shared is the loop and the error classes, not the delay budget.
//
// R67/F125 — why 55P03 (lock_not_available) joined the retryable set. This file
// used to replay 40P01 only, on the reasoning that a deadlock is the one
// contention outcome PostgreSQL documents the application as expected to retry.
// That left the *other* contention outcome unprotected: this cluster runs with a
// server-level `lock_timeout = 15s` (pgsql/data/postgresql.conf:698 and
// postgresql.auto.conf:3, with pg_db_role_setting empty — so the production
// database inherits it too). Any row-lock wait past 15s is aborted with 55P03,
// and because nothing here retried 55P03 the error went straight to the caller —
// a user-visible "canceling statement due to lock timeout" on a write that would
// have succeeded moments later. R67 measured it in the R17 harness
// (TestR17TaskCategoryConcurrency: LOCK_TIMEOUT=2 on one run, 0 on the next)
// and F125 reproduced it directly against artex_fork_test with two psql sessions.
//
// The judgement this file makes: 55P03 from a lock_timeout expiry is *transient
// contention*, not a permanent error — the blocking transaction still holds the
// lock but will release it — so for an idempotent, replayable, short transaction
// the right answer is to retry, exactly as for 40P01. It is NOT the right answer
// for every 55P03: `SELECT ... FOR UPDATE NOWAIT` (and SKIP LOCKED paths, and
// the `lock_timeout` inside a long-running DDL) return the same SQLSTATE without
// any time having been spent waiting, so a retry there is pure delay. That is
// why the 55P03 tier below is bounded and geometrically backed off rather than
// unbounded, and why only the two retryable call paths in this package opt in.
//
// NOTE: WithDeadlockRetry — the time.Sleep-bound convenience wrapper — has NO
// production caller right now; both real call sites pass their own injectable
// sleep to withDeadlockRetry directly. It is kept as the entry point for new
// callers and is covered by db/f51_retry_pool_test.go. If no caller appears,
// delete it rather than leaving an unused exported API behind.
//
// Scope note — what is deliberately NOT wrapped. A retry is safe only when the
// wrapped operation is idempotent and each attempt can start over from a clean
// state. In this codebase the write paths that PostgreSQL's own log shows
// deadlocking are already covered or are not safely replayable:
//
//   - The schema bootstrap (applySchemaWithRetry) and every Go DDL entrypoint
//     (EnsureLLMRecordsTable, EnsureLLMUsageTable) are idempotent by
//     construction (IF NOT EXISTS / ADD COLUMN IF NOT EXISTS) and retried.
//   - The task_categories writers are retried by F35's helper.
//   - Large multi-table transactions (DeleteTaskCascade, task archive/restore,
//     asset merge) are NOT wrapped: they hold explicit LOCK TABLE ... SHARE ROW
//     EXCLUSIVE for the whole transaction and take advisory locks, so a replay
//     would re-run caller-visible side effects (the DeleteTaskCascadePrepared
//     `prepare` callback stages reversible *external* work) and would duplicate
//     any work already committed by an earlier statement. Retrying those needs
//     per-call idempotency proof, not a generic wrapper.
//
// 40001 (serialization_failure) is intentionally not retried either: every
// write transaction in this package runs at the default READ COMMITTED level,
// so the code cannot produce one. Retrying a class the code never emits would
// only add a code path that is never exercised and can never be tested.

// deadlockRetryDelays bounds how many times and how long a caller waits before
// giving up. Delays are short and few on purpose: they must absorb the residual
// races PostgreSQL documents as normal under concurrency, not paper over a
// genuine lock-ordering bug by hiding it behind a long wait.
var deadlockRetryDelays = [...]time.Duration{
	2 * time.Millisecond,
	10 * time.Millisecond,
	50 * time.Millisecond,
}

// lockTimeoutRetryDelays bounds the 55P03 (lock_not_available) tier. It is
// deliberately a *different, longer* schedule than the deadlock one, because the
// two errors leave the database in opposite states:
//
//   - 40P01 means PostgreSQL already picked a victim and aborted it. The other
//     transaction now owns the locks and will run to the end, so a replay can
//     proceed as soon as the victim has unwound — hence the sub-100ms budget.
//   - 55P03 means the lock wait hit lock_timeout while the *winner is still
//     running*. Nothing has been released; a replay that does not wait for the
//     winner to commit will simply block again and burn an attempt. So the
//     first delay is already larger than the whole deadlock budget, and the
//     steps are geometric (×4) so the tier can outlive a short burst of
//     contention without paying that cost on the retries that do not need it.
//
// Three retries / 525ms total is the bound. It is short enough that a request
// under a *permanently* held lock (a long DDL, an idle-in-transaction session)
// still fails promptly with the real 55P03 instead of appearing to hang: the
// caller keeps seeing the true database condition, and the user-visible cost of
// that case is bounded at ~0.5s.
var lockTimeoutRetryDelays = [...]time.Duration{
	25 * time.Millisecond,
	100 * time.Millisecond,
	400 * time.Millisecond,
}

// isPostgresLockUnavailable reports whether err is SQLSTATE 55P03
// (lock_not_available) — what a lock_timeout expiry raises, and also what
// NOWAIT takes raise. Wrapped errors are matched through errors.As, exactly like
// isPostgresDeadlock: no message sniffing, no "timeout" substring match.
func isPostgresLockUnavailable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "55P03"
}

// WithDeadlockRetry replays fn, but only when it fails with SQLSTATE 40P01.
//
// Contract for callers:
//   - fn MUST be safe to run again from scratch after a failed attempt. Each
//     call should open its own transaction, so a retry never continues a
//     partially-applied one.
//   - fn must be idempotent: replaying it must not double-apply an effect.
//   - On exhaustion the original 40P01 is returned unchanged, never swallowed
//     and never replaced with a synthetic "too many retries" error — the
//     caller (and the user) must still see the real database condition.
//   - Any error that is not 40P01 is returned immediately after one attempt.
//
// 55P03 is deliberately NOT included here: this entry point is the schema-
// bootstrap policy, where a lock timeout is a DDL conflict with a running query
// rather than the runtime row-lock contention F125 is about. The runtime write
// paths that *are* safe to replay opt into 55P03 explicitly through
// withLockTimeoutRetry below.
func WithDeadlockRetry(fn func() error) error {
	return withDeadlockRetry(deadlockRetryDelays[:], time.Sleep, fn)
}

// withDeadlockRetry is the injectable core for the 40P01-only policy: tests pass
// their own delay list and sleep function so retry behaviour is asserted without
// real sleeping.
//
// The error class is decided by isPostgresDeadlock (db/db.go), the one predicate
// this package already used for the schema bootstrap: it matches SQLSTATE 40P01
// through errors.As and treats nothing else as retryable — no message sniffing,
// no "deadlock" substring match on an unrelated error.
func withDeadlockRetry(delays []time.Duration, sleep func(time.Duration), fn func() error) error {
	return withContentionRetry(delays, nil, sleep, fn)
}

// withLockTimeoutRetry is the injectable core for callers that may replay on
// BOTH contention classes: 40P01 (deadlock victim, immediate replay) and 55P03
// (lock-timeout expiry, replay after waiting out the holder).
//
// deadlockDelays bounds the 40P01 attempts, lockTimeoutDelays the 55P03 ones;
// each class is bounded independently and by its own schedule, and once a
// class's schedule is spent the error is returned unchanged. Callers must pass
// lockTimeoutDelays = nil for the 40P01-only policy (see withDeadlockRetry).
//
// Only wrap operations that satisfy the WithDeadlockRetry contract. The two
// current opt-ins are the task-category writers, whose operations are idempotent
// set/clear/delete statements that each open their own transaction.
func withLockTimeoutRetry(deadlockDelays, lockTimeoutDelays []time.Duration, sleep func(time.Duration), fn func() error) error {
	return withContentionRetry(deadlockDelays, lockTimeoutDelays, sleep, fn)
}

// withContentionRetry is the single retry loop for the whole package. The two
// policies above differ only in which SQLSTATEs they replay and in the schedule
// they sleep on, so both go through here instead of through copies that could
// drift apart.
//
// Attempt accounting: each class counts its own attempts, so a class is retried
// while its count < len(its schedule). A persistent error of one class therefore
// produces exactly len(that schedule)+1 calls of fn and is then returned
// verbatim. The counters are per class rather than shared on purpose — a 55P03
// must not consume a 40P01's budget or vice versa, or an unlucky interleaving
// would cut one class short. The worst case is still bounded and small:
// len(deadlockDelays)+len(lockTimeoutDelays)+1 calls (7 for the runtime path),
// and a class whose schedule is nil/empty is never retried at all.
func withContentionRetry(deadlockDelays, lockTimeoutDelays []time.Duration, sleep func(time.Duration), fn func() error) error {
	deadlockAttempts, lockTimeoutAttempts := 0, 0
	for {
		err := fn()
		if err == nil {
			return nil
		}
		if isPostgresLockUnavailable(err) {
			if lockTimeoutAttempts >= len(lockTimeoutDelays) {
				return err
			}
			sleep(lockTimeoutDelays[lockTimeoutAttempts])
			lockTimeoutAttempts++
			continue
		}
		if !isPostgresDeadlock(err) || deadlockAttempts >= len(deadlockDelays) {
			return err
		}
		sleep(deadlockDelays[deadlockAttempts])
		deadlockAttempts++
	}
}
