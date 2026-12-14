package db

import (
	"database/sql"
	"testing"
)

// R84: the ledger task_id predicate must (a) keep the exact legacy match set and
// (b) be sargable — no COALESCE() wrapping the column.
//
// R95: this used to require ARTEX_PG_DSN and SKIP otherwise. The fork documents
// ARTEX_CONFIG as the way to point tests at the DB, so a run set up exactly as
// documented left this guard silently skipped — and a mutation that put
// `COALESCE(task_id,'') = $1` back into taskLedgerTextTaskIDPredicate still came
// out GREEN. Resolve through db.DSN() like every other db test; the environment
// that actually requires ARTEX_PG_DSN for isolation (llmrec/T1/T14) resolves its
// own DSN separately and is unaffected.
func TestR84LedgerTextTaskIDPredicate(t *testing.T) {
	dsn, _, err := DSN()
	if err != nil {
		f178DBUnavailable(t, err)
	}
	if f52IsProductionDSN(dsn) {
		t.Skipf("DSN points at the production database — skipping")
	}
	d, err := Open(dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer d.Close()

	pred := taskLedgerTextTaskIDPredicate("task_id")

	// (b) the predicate must not wrap the column in an expression.
	if got := pred; len(got) == 0 || containsAny(got, "COALESCE(task_id") {
		t.Fatalf("predicate still wraps the column: %s", got)
	}

	// (a) equivalence on a synthetic table covering every spelling of "unset":
	// NULL (what the writers store), '' (defensive arm) and a real id.
	if _, err := d.Exec(`CREATE TEMP TABLE r84_ledger (id bigserial primary key, task_id text)`); err != nil {
		t.Fatalf("temp table: %v", err)
	}
	if _, err := d.Exec(`INSERT INTO r84_ledger(task_id) VALUES (NULL),(''),('42'),('42'),('43'),(' 42')`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	type tc struct {
		param string
		old   int
	}
	cases := []tc{{"42", 0}, {"", 0}, {"43", 0}, {"999", 0}, {" 42", 0}}
	for i := range cases {
		c := &cases[i]
		oldQ := `SELECT count(*) FROM r84_ledger WHERE COALESCE(task_id,'') = $1`
		if err := d.QueryRow(oldQ, c.param).Scan(&c.old); err != nil {
			t.Fatalf("old %q: %v", c.param, err)
		}
		var neu int
		newQ := `SELECT count(*) FROM r84_ledger WHERE ` + pred
		if err := d.QueryRow(newQ, c.param).Scan(&neu); err != nil {
			t.Fatalf("new %q: %v", c.param, err)
		}
		if neu != c.old {
			t.Errorf("param %q: legacy COALESCE matched %d, new predicate matches %d", c.param, c.old, neu)
		}
		t.Logf("param %-5q legacy=%d new=%d", c.param, c.old, neu)
	}
	_ = sql.ErrNoRows
}

func containsAny(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
