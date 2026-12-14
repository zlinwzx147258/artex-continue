package db

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// F140: R84 fixed the COALESCE-wrapped task_id predicate in the archive/restore
// paths and left three more behind (db/commands.go LLMTasks `<> ''`,
// db/commands.go DeleteLLMRecords `= $1`, db/tasks.go DeleteTaskCascadePrepared
// `= $1`). This file pins the two properties that make each rewrite safe, for all
// three call sites at once:
//
//	(a) EQUIVALENCE — the new wording must match exactly the legacy set for
//	    task_id = NULL, task_id = '' and task_id = '42'. R84's own note is why this
//	    is not optional: its first draft wrote `col=''` and silently dropped the
//	    NULL rows, and only a test caught it. The NULL arm is the whole subtlety,
//	    so it is asserted explicitly rather than inferred.
//	(b) SARGABILITY — no COALESCE() may wrap the column in a predicate, or no
//	    index can ever answer it. EXPLAIN is the real proof (see the F140 report:
//	    the legacy form seq-scans even with idx_llm_records_task present); the
//	    static check below is the always-on guard that fails on reintroduction.
//
// The behavioural checks drive the real call sites, not a copy of the SQL, so an
// edit that widens or narrows the match set fails here.

// f140SetupDB opens the configured test database and refuses to proceed against
// the production one — these tests insert and delete llm_records rows.
func f140SetupDB(t *testing.T) *DB {
	t.Helper()
	dsn, _, err := DSN()
	if err != nil {
		f178DBUnavailable(t, err)
	}
	if f52IsProductionDSN(dsn) {
		t.Skipf("DSN points at the production database — skipping destructive F140 assertions")
	}
	d, err := Open(dsn)
	if err != nil {
		f178DBUnavailable(t, err)
	}
	// Close via t.Cleanup, NOT a caller-side `defer d.Close()`: t.Cleanup callbacks
	// run after the test function's own defers, so a deferred Close would shut the
	// pool down before f140SeedLedger's cleanup DELETE ran — the delete would fail
	// silently and the rows would leak into the next run's fixtures. Registering
	// this first also makes it run LAST (cleanups are LIFO).
	t.Cleanup(func() { _ = d.Close() })
	// llm_records is NOT in schema.sql — the production path creates it from
	// EnsureLLMRecordsTable (db/commands.go), called during startup. A cold
	// database therefore has no such table unless something runs the app first,
	// and this test used to fail with "relation llm_records does not exist"
	// (R93). Create it explicitly, the way the other db tests that touch this
	// table already do (e.g. finding_traffic_archive_test.go).
	if err := d.EnsureLLMRecordsTable(); err != nil {
		t.Fatalf("ensure llm_records: %v", err)
	}
	return d
}

// f140SeedLedger writes one llm_records row per requested task_id, tagging every
// row with a marker session_id so the test finds and removes exactly its own data.
// InsertLLMRecord is the production writer and applies nullIfEmpty itself, which
// is precisely how NULL task_id rows come to exist.
func f140SeedLedger(t *testing.T, d *DB, marker string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := d.InsertLLMRecord(&LLMRecord{
			Model: "f140-model", SessionID: marker, TaskID: id, Worker: "f140-worker", Status: "ok",
		}); err != nil {
			t.Fatalf("insert (task_id=%q): %v", id, err)
		}
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM llm_records WHERE session_id=$1`, marker) })
}

// f140LegacyCount is the session-scoped ground truth: what the *legacy* wording
// matches among this test's own rows.
func f140LegacyCount(t *testing.T, d *DB, marker, p string) int {
	t.Helper()
	var n int
	err := d.QueryRow(`SELECT count(*) FROM llm_records
WHERE session_id=$1 AND COALESCE(task_id,'')=$2`, marker, p).Scan(&n)
	if err != nil {
		t.Fatalf("legacy count (%q): %v", p, err)
	}
	return n
}

// f140LegacyCountTableWide is the unscoped ground truth. DeleteLLMRecords is not
// session-scoped, so its row count must be compared against the whole table —
// comparing it to a session-scoped number silently measures other tests' rows.
func f140LegacyCountTableWide(t *testing.T, d *DB, p string) int {
	t.Helper()
	var n int
	err := d.QueryRow(`SELECT count(*) FROM llm_records WHERE COALESCE(task_id,'')=$1`, p).Scan(&n)
	if err != nil {
		t.Fatalf("legacy table-wide count (%q): %v", p, err)
	}
	return n
}

// f140Ids are deliberately implausible registry ids so another test's fixture
// cannot share them; a collision would make a table-wide count unattributable.
const (
	f140RealID    = "814042042"
	f140SiblingID = "814042043"
)

// TestF140LLMTasksExcludesNullAndEmpty covers db/commands.go LLMTasks.
func TestF140LLMTasksExcludesNullAndEmpty(t *testing.T) {
	d := f140SetupDB(t)

	marker := "f140-llmtasks-marker"
	// NULL, '', and two spellings of a real id.
	f140SeedLedger(t, d, marker, "", "", f140RealID, f140RealID, f140SiblingID)

	if legacy := f140LegacyCount(t, d, marker, f140RealID); legacy != 2 {
		t.Fatalf("fixture sanity: legacy set for %s = %d, want 2", f140RealID, legacy)
	}
	if legacy := f140LegacyCount(t, d, marker, ""); legacy != 2 {
		t.Fatalf("fixture sanity: legacy '' set = %d, want 2 (NULL + empty)", legacy)
	}

	tasks, err := d.LLMTasks()
	if err != nil {
		t.Fatalf("LLMTasks: %v", err)
	}
	byID := map[string]int{}
	for _, it := range tasks {
		byID[it.TaskID] = it.Count
	}
	// The legacy `<> ''` matched neither NULL nor '' — so neither may surface here.
	if _, ok := byID[""]; ok {
		t.Errorf(`LLMTasks surfaced an empty task_id: COALESCE(task_id,'')<>'' excluded NULL and '' alike`)
	}
	if got := byID[f140RealID]; got != 2 {
		t.Errorf("task %s: want 2, got %d — real ids must still group", f140RealID, got)
	}
	if got := byID[f140SiblingID]; got != 1 {
		t.Errorf("task %s: want 1, got %d", f140SiblingID, got)
	}
}

// TestF140DeleteLLMRecordsMatchesLegacySet covers db/commands.go DeleteLLMRecords.
// Destructive, so the NULL and empty-string rows are seeded *and* asserted to
// survive: the legacy predicate never matched them, and a rewrite that widened
// the delete would be unrecoverable.
func TestF140DeleteLLMRecordsMatchesLegacySet(t *testing.T) {
	d := f140SetupDB(t)

	marker := "f140-delrec-marker"
	target := f140RealID
	f140SeedLedger(t, d, marker, target, target, "", "", f140SiblingID)

	// DeleteLLMRecords is NOT session-scoped: it removes every row with that
	// task_id table-wide, so the expected count is the table-wide legacy set.
	before := f140LegacyCountTableWide(t, d, target)
	if before < 2 {
		t.Fatalf("fixture sanity: legacy set for %q = %d, want >= 2 (our two rows)", target, before)
	}
	// The invariant that matters: whatever the rewrite does to a real id, the
	// NULL/'' rows (which the legacy predicate could never equal) are untouched.
	unassignedBefore := f140LegacyCountTableWide(t, d, "")
	if unassignedBefore < 2 {
		t.Fatalf("fixture sanity: legacy '' set = %d, want >= 2 (NULL + empty)", unassignedBefore)
	}

	n, err := d.DeleteLLMRecords(target)
	if err != nil {
		t.Fatalf("DeleteLLMRecords: %v", err)
	}
	if int(n) != before {
		t.Errorf("DeleteLLMRecords removed %d rows, table-wide legacy set was %d", n, before)
	}

	var ownedLeft, siblingLeft int
	if err := d.QueryRow(`SELECT count(*) FROM llm_records WHERE session_id=$1 AND task_id=$2`, marker, target).Scan(&ownedLeft); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT count(*) FROM llm_records WHERE session_id=$1 AND task_id=$2`, marker, f140SiblingID).Scan(&siblingLeft); err != nil {
		t.Fatal(err)
	}
	if ownedLeft != 0 {
		t.Errorf("target rows left = %d, want 0", ownedLeft)
	}
	if siblingLeft != 1 {
		t.Errorf("sibling task row: %d left, want 1 — the rewrite over-deleted", siblingLeft)
	}
	if after := f140LegacyCountTableWide(t, d, ""); after != unassignedBefore {
		t.Errorf("unassigned (NULL/'') rows: %d, want %d — the rewrite must not touch them",
			after, unassignedBefore)
	}
	// The empty-task guard must stay in force (it is what makes the '' arm dead
	// code on this path).
	if _, err := d.DeleteLLMRecords("   "); err == nil {
		t.Errorf("DeleteLLMRecords accepted a blank task — the COALESCE(col,'')='' wipe guard is gone")
	}
}

// TestF140DeleteTaskCascadeLLMRecordsMatchesLegacySet covers db/tasks.go — the
// same predicate inside the task-deletion transaction (tx.Exec, not d.Exec).
func TestF140DeleteTaskCascadeLLMRecordsMatchesLegacySet(t *testing.T) {
	d := f140SetupDB(t)

	task, err := d.CreateTask("f140 llm purge", "delete llm records with the task", nil, 0, 0)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	id := strconv.FormatInt(task.ID, 10)
	marker := "f140-cascade-marker-" + id
	otherMarker := marker + "-other"
	other := f140SiblingID

	// The task's own row (must go), plus NULL and '' rows (must stay: the legacy
	// wording never matched them), plus an unrelated real id (must stay).
	f140SeedLedger(t, d, marker, id, "", "")
	f140SeedLedger(t, d, otherMarker, other)

	if got := f140LegacyCount(t, d, marker, id); got != 1 {
		t.Fatalf("fixture sanity: legacy set for task %s = %d, want 1", id, got)
	}
	unassignedBefore := f140LegacyCount(t, d, marker, "")
	if unassignedBefore != 2 {
		t.Fatalf("fixture sanity: legacy '' set = %d, want 2 (NULL + empty)", unassignedBefore)
	}

	if _, err := d.DeleteTaskCascade(task.ID, false, false, true); err != nil {
		t.Fatalf("DeleteTaskCascade: %v", err)
	}

	var realLeft, unassignedLeft, otherLeft int
	if err := d.QueryRow(`SELECT count(*) FROM llm_records WHERE session_id=$1 AND task_id=$2`, marker, id).Scan(&realLeft); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT count(*) FROM llm_records WHERE session_id=$1`, marker).Scan(&unassignedLeft); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT count(*) FROM llm_records WHERE session_id=$1`, otherMarker).Scan(&otherLeft); err != nil {
		t.Fatal(err)
	}
	if realLeft != 0 {
		t.Errorf("cascade left %d row(s) for the deleted task %s — the in-tx purge missed its target", realLeft, id)
	}
	if unassignedLeft != unassignedBefore {
		t.Errorf("cascade removed unassigned rows: %d left, want %d (NULL/'' must survive, as under the legacy predicate)",
			unassignedLeft, unassignedBefore)
	}
	if otherLeft != 1 {
		t.Errorf("cascade over-deleted an unrelated task's row (left=%d, want 1)", otherLeft)
	}
	_, _ = d.Exec(`DELETE FROM llm_records WHERE session_id=$1`, otherMarker)
}

// TestF140GeneratorPreservesNullArm pins the part of R84's generator that the
// call-site tests above structurally CANNOT reach: the empty-parameter case.
//
// Both destructive callers are guarded against an empty task (DeleteLLMRecords
// rejects it; DeleteTaskCascadePrepared always passes a real id), so the empty-parameter arm
// never runs in production paths — which is exactly why it needs its own
// test. R84's first draft compared the column to the empty string here, silently
// dropping every NULL row;
// that is a *non-trivial* equivalence and this test is what keeps it honest.
//
// The final assertion is the load-bearing one: it computes the naive rewrite's
// count and requires it to DIFFER, so the test fails if the NULL arm is ever
// removed AND would also fail if the fixture stopped producing NULL rows.
func TestF140GeneratorPreservesNullArm(t *testing.T) {
	d := f140SetupDB(t)

	if _, err := d.Exec(`CREATE TEMP TABLE f140_gen (id bigserial primary key, task_id text) ON COMMIT PRESERVE ROWS`); err != nil {
		t.Fatalf("temp table: %v", err)
	}
	// every spelling of "unset" plus two rows sharing a real id.
	if _, err := d.Exec(`INSERT INTO f140_gen(task_id) VALUES (NULL),(''),('42'),('42'),('43'),(' 42')`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	pred := taskLedgerTextTaskIDPredicate("task_id")

	type tc struct {
		param  string
		legacy int
		naive  int
	}
	cases := []tc{{"42", 0, 0}, {"", 0, 0}, {"43", 0, 0}, {"999", 0, 0}}
	for i := range cases {
		c := &cases[i]
		if err := d.QueryRow(`SELECT count(*) FROM f140_gen WHERE COALESCE(task_id,'')=$1`, c.param).Scan(&c.legacy); err != nil {
			t.Fatalf("legacy %q: %v", c.param, err)
		}
		var got int
		if err := d.QueryRow(`SELECT count(*) FROM f140_gen WHERE `+pred, c.param).Scan(&got); err != nil {
			t.Fatalf("generator %q: %v", c.param, err)
		}
		if got != c.legacy {
			t.Errorf("param %q: legacy COALESCE matched %d rows, generator matches %d — not equivalent",
				c.param, c.legacy, got)
		}
		// the naive rewrite, for contrast
		if err := d.QueryRow(`SELECT count(*) FROM f140_gen WHERE task_id=$1`, c.param).Scan(&c.naive); err != nil {
			t.Fatalf("naive %q: %v", c.param, err)
		}
		t.Logf("param %-4q legacy=%d generator=%d naive=`task_id=$1`=%d", c.param, c.legacy, got, c.naive)
	}

	// The empty parameter is the arm under test: it must match NULL *and* ''.
	if cases[1].legacy != 2 {
		t.Fatalf("fixture sanity: legacy '' set = %d, want 2 (NULL + empty)", cases[1].legacy)
	}
	if cases[1].naive == cases[1].legacy {
		t.Errorf("the naive `task_id=$1` rewrite matches the legacy set for an empty param (%d) — "+
			"this fixture no longer contains a NULL row, so the NULL arm is untested",
			cases[1].naive)
	}
}

// f140WrapPredicateRe matches a comparison *applied to* a COALESCE-wrapped
// task_id — the shape that defeats every index. It deliberately requires the
// operator to be adjacent to the call, so a projection (a SELECT list holding
// COALESCE(task_id, ...)) and Go's own `:=` assignment are not false hits; a
// first draft matched any `=` on the line and flagged two SELECT lists.
var f140WrapPredicateRe = regexp.MustCompile(
	`COALESCE\s*\(\s*task_id\s*,\s*''\s*\)\s*(=|<>|!=|>=|<=|<|>|LIKE|ILIKE|IS\s+DISTINCT)`)

// TestF140NoColumnWrappingInEmittedSQL is the static guard. EXPLAIN is the real
// proof of sargability; this keeps a regression from being invisible whenever a
// planner legitimately prefers a seq scan on a small table.
func TestF140NoColumnWrappingInEmittedSQL(t *testing.T) {
	for _, f := range []string{"commands.go", "tasks.go", "task_archives.go", "task_archives_restore.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			code := line
			if idx := strings.Index(code, "//"); idx >= 0 {
				code = code[:idx] // comments legitimately quote the old wording
			}
			if m := f140WrapPredicateRe.FindString(code); m != "" {
				t.Errorf("%s:%d wraps task_id in a predicate (matched %q) — no index can answer it: %s",
					f, i+1, m, strings.TrimSpace(line))
			}
		}
	}
}
