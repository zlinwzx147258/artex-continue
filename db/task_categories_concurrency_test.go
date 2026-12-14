package db

import (
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// Task-category concurrency regression test (R17).
//
// It drives the write paths of task_categories.go against real PostgreSQL
// concurrency -- SetTaskCategory || SetTasksCategory || DeleteTaskCategory ||
// ListTaskCategories -- and counts deadlocks (40P01), lock timeouts (55P03) and
// FK violations (23503).
//
// Both error classes are regressions this test exists to catch, and both were
// reproduced with these exact counters before the fix:
//
//   - 40P01: the category paths took their row locks in disagreeing orders.
//     DeleteTaskCategory let the ON DELETE SET NULL cascade walk the tasks rows
//     in tasks_category_id_fkey order while a batch move's UPDATE walked them in
//     plan order, so two writers over an overlapping row set could cycle.
//   - 23503: originally fixed by taking an explicit lock on the category before
//     touching a task; losing that lock brings the foreign key violation back.
//
// The invariant asserted here is what a *caller* observes: the category writers
// retry a 40P01 internally, so `DEADLOCK == 0` means no request ever failed with
// one. That retry is bounded and re-raises on exhaustion, which is pinned
// separately by TestTaskCategoryDeadlockRetrySurfaces -- a test that needs no
// database.
//
// The workload scales with ARTEX_R17_ROUNDS / ARTEX_R17_WORKERS so a longer soak
// is a rerun rather than an edit. Under -short it is skipped: every round opens
// real transactions and the whole test takes minutes.
const (
	r17DefaultRounds  = 15
	r17DefaultWorkers = 16
	r17OpsPerWorker   = 4
	r17NumCategories  = 8
	r17NumTasks       = 40
	r17BatchSize      = 6
)

// r17PgLog is an optional path (via ARTEX_TEST_PG_LOG) to PostgreSQL's stderr log. It is
// only read to *report* how much category contention the server saw; see
// r17ReportServerContention for why that is a log line and not an assertion.
var r17PgLog = os.Getenv("ARTEX_TEST_PG_LOG")

type r17Counters struct {
	ok          atomic.Int64
	expected    atomic.Int64 // category/task simply gone — a legitimate race outcome
	deadlock    atomic.Int64 // 40P01
	lockTimeout atomic.Int64 // 55P03
	fkViolation atomic.Int64 // 23503
	other       atomic.Int64

	mu          sync.Mutex
	observed    []string // full text of every error handed back to a caller
	unavailable atomic.Int64
}

// r17IsUnavailable reports whether err means "the server was not there", as
// opposed to "the server refused the statement". This development PostgreSQL is
// shared by every test binary on the machine, so a soak that widens the pool can
// be refused a connection (dial error, or 53300 once max_connections=100 is
// reached). That is an environment condition, not a property of the code under
// test, and counting it as a defect would make the suite depend on what the other
// packages happen to be doing.
func r17IsUnavailable(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "53300" {
		return true
	}
	msg := err.Error()
	for _, s := range []string{
		"failed to connect", "actively refused", "connection refused",
		"too many clients", "server closed the connection unexpectedly",
		"connectex", "dial tcp", "no such host",
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

func (c *r17Counters) classify(err error) {
	if err == nil {
		c.ok.Add(1)
		return
	}
	// Keep the whole message: the point of this harness is to name the exact
	// error a caller saw, and a bare counter cannot distinguish a refused
	// connection from a genuine defect.
	c.mu.Lock()
	c.observed = append(c.observed, strings.Join(strings.Fields(err.Error()), " "))
	c.mu.Unlock()

	if r17IsUnavailable(err) {
		c.unavailable.Add(1)
		return
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "40P01":
			c.deadlock.Add(1)
			return
		case "55P03":
			c.lockTimeout.Add(1)
			return
		case "23503":
			c.fkViolation.Add(1)
			return
		}
	}
	if errors.Is(err, ErrTaskCategoryNotFound) ||
		errors.Is(err, ErrTaskCategoryTaskNotFound) ||
		errors.Is(err, ErrTaskCategoryNameConflict) {
		c.expected.Add(1)
		return
	}
	c.other.Add(1)
}

func (c *r17Counters) String() string {
	return fmt.Sprintf("ok=%d expected=%d DEADLOCK=%d LOCK_TIMEOUT=%d FK_23503=%d unavailable=%d other=%d",
		c.ok.Load(), c.expected.Load(), c.deadlock.Load(), c.lockTimeout.Load(),
		c.fkViolation.Load(), c.unavailable.Load(), c.other.Load())
}

func (c *r17Counters) observedErrors() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.observed...)
}

// r17ErrorSummary groups the errors a caller actually received so a failure
// message names them instead of only counting them.
func r17ErrorSummary(observed []string) string {
	if len(observed) == 0 {
		return " none"
	}
	counts := map[string]int{}
	for _, e := range observed {
		if len(e) > 200 {
			e = e[:200] + "..."
		}
		counts[e]++
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "\n    x%d %s", counts[k], k)
	}
	return b.String()
}

func r17EnvInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

// TestR17TaskCategoryConcurrency hammers the category write paths with real PG
// transactions. Default scale 15 rounds x 16 goroutines x 4 ops; override with
// ARTEX_R17_ROUNDS and ARTEX_R17_WORKERS.
func TestR17TaskCategoryConcurrency(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping task-category concurrency soak in -short mode")
	}
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	defer d.Close()

	// Widen past the production cap of 32 so every goroutine is actually inside a
	// transaction at the same time (max_connections=100, ~35 in use elsewhere).
	d.SetMaxOpenConns(r17DefaultWorkers + 16)
	d.SetMaxIdleConns(r17DefaultWorkers + 16)

	// The concurrent workers stay on d (inherited 15s, asserted below). Only the
	// sequential setup is fenced — see r17FencedHandle.
	dFence := r17FencedHandle(t, testDSN(t))
	dFence.SetMaxOpenConns(4)
	dFence.SetMaxIdleConns(4)

	rounds := r17EnvInt("ARTEX_R17_ROUNDS", r17DefaultRounds)
	workers := r17EnvInt("ARTEX_R17_WORKERS", r17DefaultWorkers)
	const (
		opsPerW   = r17OpsPerWorker
		numCats   = r17NumCategories
		numTasks  = r17NumTasks
		batchSize = r17BatchSize
	)

	// Snapshot the log length so the contention report only covers this run: the
	// shared dev server also logs the other test binaries' work.
	logOffset := r17LogSize()

	// Fixed task pool. These rows are what DeleteTaskCategory clears through its
	// ON DELETE SET NULL foreign key, and what SetTaskCategory/SetTasksCategory
	// update.
	taskIDs := make([]int64, 0, numTasks)
	for i := range numTasks {
		task, err := d.CreateTaskWithOptions(
			fmt.Sprintf("r17 cat task %d", i), "r17 concurrency probe", TaskCreateOptions{})
		if err != nil {
			t.Fatalf("create task: %v", err)
		}
		taskIDs = append(taskIDs, task.ID)
	}
	t.Cleanup(func() {
		for _, id := range taskIDs {
			_, _ = d.Exec(`DELETE FROM tasks WHERE id=$1`, id)
		}
	})

	var (
		liveMu  sync.Mutex
		liveIDs []int64
	)
	snapshot := func() []int64 {
		liveMu.Lock()
		defer liveMu.Unlock()
		out := make([]int64, len(liveIDs))
		copy(out, liveIDs)
		return out
	}
	ensureCats := func(tag string) {
		liveMu.Lock()
		defer liveMu.Unlock()
		// Recreate any category that a concurrent delete removed this round.
		if len(liveIDs) >= numCats {
			return
		}
		have := len(liveIDs)
		for i := have; i < numCats; i++ {
			name := fmt.Sprintf("r17 %s #%d", tag, i)
			// dFence: category creation is a single INSERT, but it is still a
			// sequential setup write inside the round and is called from worker
			// goroutines when a round ran the pool dry; fencing it keeps the
			// "no setup write times out" property without touching the workers'
			// own assertions.
			c, err := dFence.CreateTaskCategory(name)
			if err != nil {
				continue
			}
			liveIDs = append(liveIDs, c.ID)
		}
	}

	var global r17Counters
	start := time.Now()

	for round := range rounds {
		tag := fmt.Sprintf("r%d-%d", round, time.Now().UnixNano())
		liveMu.Lock()
		liveIDs = liveIDs[:0]
		liveMu.Unlock()
		ensureCats(tag)
		// Seed each task into some live category so the FK/ON DELETE SET NULL
		// path has rows to move. Written through the fenced handle: see
		// r17FencedHandle — these sequential writes are the ones R67 caught
		// timing out against the inherited 15s, not the concurrent workload.
		seed := snapshot()
		for i, tid := range taskIDs {
			if len(seed) == 0 {
				break
			}
			cid := seed[i%len(seed)]
			if _, err := dFence.SetTaskCategory(tid, &cid); err != nil {
				t.Fatalf("seed round %d: %v", round, err)
			}
		}

		var wg sync.WaitGroup
		gate := make(chan struct{})
		for w := range workers {
			wg.Add(1)
			go func(seedRand uint64) {
				defer wg.Done()
				rng := rand.New(rand.NewPCG(seedRand, 0x9E3779B97F4A7C15))
				<-gate
				for range opsPerW {
					cats := snapshot()
					if len(cats) == 0 {
						ensureCats(tag)
						continue
					}
					switch rng.IntN(10) {
					case 0, 1, 2, 3: // SetTaskCategory -> category
						cid := cats[rng.IntN(len(cats))]
						tid := taskIDs[rng.IntN(len(taskIDs))]
						_, err := d.SetTaskCategory(tid, &cid)
						global.classify(err)
					case 4, 5: // SetTaskCategory -> uncategorized
						tid := taskIDs[rng.IntN(len(taskIDs))]
						_, err := d.SetTaskCategory(tid, nil)
						global.classify(err)
					case 6, 7: // SetTasksCategory batch
						cid := cats[rng.IntN(len(cats))]
						n := 1 + rng.IntN(batchSize)
						batch := make([]int64, 0, n)
						for range n {
							batch = append(batch, taskIDs[rng.IntN(len(taskIDs))])
						}
						_, _, err := d.SetTasksCategory(batch, &cid)
						global.classify(err)
					case 8: // DeleteTaskCategory
						cid := cats[rng.IntN(len(cats))]
						if deleted, err := d.DeleteTaskCategory(cid); err != nil {
							global.classify(err)
						} else {
							global.classify(nil)
							if deleted {
								liveMu.Lock()
								for i, v := range liveIDs {
									if v == cid {
										liveIDs = append(liveIDs[:i], liveIDs[i+1:]...)
										break
									}
								}
								liveMu.Unlock()
							}
						}
					default: // ListTaskCategories
						_, err := d.ListTaskCategories()
						global.classify(err)
					}
				}
			}(uint64(w)*0x9E3779B97F4A7C15 + uint64(round))
		}
		close(gate)
		wg.Wait()

		// Recreate what the round's deletes removed.
		liveMu.Lock()
		liveIDs = liveIDs[:0]
		liveMu.Unlock()
		ensureCats(tag)
	}

	elapsed := time.Since(start)
	observed := global.observedErrors()
	t.Logf("R17 task_categories: %d rounds x %d workers x %d ops in %s", rounds, workers, opsPerW, elapsed.Round(time.Millisecond))
	t.Logf("R17 task_categories counters: %s", global.String())
	if n := global.unavailable.Load(); n != 0 {
		t.Logf("R17 %d operation(s) could not reach PostgreSQL at all (refused connection / 53300) — "+
			"environment contention from the other test binaries sharing this server, excluded from the assertions", n)
	}
	if len(observed) != 0 {
		t.Logf("R17 errors handed to callers:%s", r17ErrorSummary(observed))
	}
	r17ReportServerContention(t, logOffset)

	// The assertions are deliberately on the errors a *caller* received. A
	// deadlock that the writers' bounded retry absorbed is not a caller-visible
	// failure, so it must not fail the suite; a deadlock that escaped the retry
	// must. Whether the retry can swallow an unbounded amount is answered by
	// TestTaskCategoryDeadlockRetrySurfaces, not by inspecting this shared log.
	if n := global.deadlock.Load(); n != 0 {
		t.Errorf("R17 DEADLOCK(40P01) count = %d, want 0 (escaped the retry); distinct errors:%s",
			n, r17ErrorSummary(observed))
	}
	if n := global.lockTimeout.Load(); n != 0 {
		t.Errorf("R17 LOCK TIMEOUT(55P03) count = %d, want 0; distinct errors:%s",
			n, r17ErrorSummary(observed))
	}
	if n := global.fkViolation.Load(); n != 0 {
		t.Errorf("R17 FK VIOLATION(23503) count = %d, want 0 (this is the bug the category lock fixes); distinct errors:%s",
			n, r17ErrorSummary(observed))
	}
	if n := global.other.Load(); n != 0 {
		t.Errorf("R17 unexpected error count = %d, want 0; distinct errors:%s",
			n, r17ErrorSummary(observed))
	}
}

// r17FencedHandle opens a second handle on the same test database whose sessions
// all run with `lock_timeout = 0`.
//
// F125/R67 — why this exists, and why it is a handle and not `SET LOCAL`.
//
// This cluster sets `lock_timeout = 15s` server-side (pgsql/data/postgresql.conf
// :698 and postgresql.auto.conf:3; pg_db_role_setting is empty, so the production
// database inherits it too). db/testmain_test.go clears it only on the single
// suite-advisory-lock session, so every transaction the category writers open on
// the pool still inherits 15s.
//
// R67 measured what that does to this harness: run at default scale twice, the
// same assertion passed once (LOCK_TIMEOUT=0) and failed once (LOCK_TIMEOUT=2),
// with DEADLOCK=0 both times. The 55P03 that escaped was not the concurrent
// workload finding a real lock cycle — PostgreSQL aborts the *waiter* of a lock
// cycle as 40P01, not 55P03 — it was the sequential setup (up to numTasks=40
// back-to-back SetTaskCategory calls inside the round budget) losing a
// wall-clock race with the previous round still draining. That is harness noise.
//
// `SET LOCAL lock_timeout = 0` cannot fix it: SetTaskCategory opens its own
// transaction (setTaskCategoryOnce → d.Begin()), which database/sql routes to
// whatever pooled connection is free, not to the session that ran SET LOCAL. The
// setting has to be attached to the sessions themselves, which is what the
// `options` startup parameter does per connection.
//
// Scope of the fence is deliberately narrow: ONLY the sequential setup (the
// seeding writes and the ensureCats round-robin above) uses this handle. The
// concurrent workers keep `d` and its inherited 15s, so "no 55P03 reached a
// caller" stays a real assertion about the retry path (F125) rather than
// something the harness has engineered away — see
// TestF125TaskCategoryRetryAbsorbsLockTimeout and
// TestF125EndToEndLockTimeoutEscapesOldPolicyAndIsAbsorbedByNew.
func r17FencedHandle(t *testing.T, dsn string) *DB {
	t.Helper()
	joiner := "?"
	if strings.Contains(dsn, "?") {
		joiner = "&"
	}
	fenced, err := Open(dsn + joiner + "options=-c%20lock_timeout%3D0")
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { fenced.Close() })
	// Prove the fence took effect rather than assuming the driver honored
	// `options`: if this is not 0 the harness would silently go back to racing
	// the 15s wall, which is the exact flake this removes.
	for i := 0; i < 3; i++ {
		var got string
		if err := fenced.QueryRow(`SHOW lock_timeout`).Scan(&got); err != nil {
			t.Fatalf("read lock_timeout from the fenced handle: %v", err)
		}
		if got == "0" {
			return fenced
		}
	}
	t.Fatalf("fenced R17 handle still reports lock_timeout != 0 after 3 sessions; "+
		"the harness would race the server's 15s default again (dsn=%s)", dsn)
	return nil
}

func r17LogSize() int64 {
	st, err := os.Stat(r17PgLog)
	if err != nil {
		return 0
	}
	return st.Size()
}

func r17LogTail(from int64) string {
	if from == 0 {
		return ""
	}
	f, err := os.Open(r17PgLog)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() <= from {
		return ""
	}
	const maxRead = 1 << 22 // 4 MiB is far more than one run can produce
	start := max(from, st.Size()-maxRead)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return ""
	}
	buf, err := io.ReadAll(f)
	if err != nil {
		return ""
	}
	return string(buf)
}

// r17ReportServerContention logs how many deadlocks the server recorded that
// mention the category statements. It is a report, not an assertion, for two
// reasons: this PostgreSQL instance is shared with the other test binaries, so
// the window contains their deadlocks too, and PostgreSQL interleaves the
// multi-line records of concurrent sessions, so the text cannot be attributed to
// one statement pair by splitting on the "deadlock detected" marker alone.
// Turning that number into an assertion would make the suite depend on what
// unrelated packages happen to be running.
func r17ReportServerContention(t *testing.T, logOffset int64) {
	t.Helper()
	tail := r17LogTail(logOffset)
	if tail == "" {
		return
	}
	records, schemaMigration := 0, 0
	for _, chunk := range strings.Split(tail, "deadlock detected")[1:] {
		if !strings.Contains(chunk, "category_id") && !strings.Contains(chunk, "task_categories") {
			continue
		}
		records++
		if strings.Contains(chunk, "AccessExclusiveLock") {
			schemaMigration++
		}
	}
	t.Logf("R17 server log: %d deadlock record(s) in this window mention the category statements "+
		"(%d of them against a concurrent schema-migration DDL); counts include other packages sharing this server",
		records, schemaMigration)
}
