package db

import (
	"testing"
)

// F67: pins the CompleteIntercept error contract that a regression broke.
//
// The narrow WHERE clause (run_id + tool_use_id + effective_action='allow' +
// execution_status='awaiting_result') makes a non-matching UPDATE a designed
// no-op. A change that mapped "0 rows affected" onto sql.ErrNoRows turned those
// benign outcomes into errors; intercept.bindResult logs every non-nil error as
// "[intercept] 写入工具结果失败", so routine events (cross-run result, denied
// tool, duplicate/late result) started emitting misleading ERROR lines.
//
// This test asserts BOTH halves of the contract: benign no-op => nil (silent),
// and a real driver failure => still returned (never swallowed).
func TestF67CompleteInterceptBenignNoOpIsSilent(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })

	create := func(t *testing.T, audit *InterceptAudit) int64 {
		t.Helper()
		id, err := d.CreateInterceptPending(0, 0, "f67-complete-contract", "test", "Write",
			[]byte(`{"path":"report.md"}`), "[模型] 请确认", audit)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_pending WHERE id=$1`, id) })
		return id
	}

	t.Run("run_id mismatch is silent", func(t *testing.T) {
		id := create(t, &InterceptAudit{RunID: "run", ToolUseID: "call", Correlation: "exact", InitialAction: "ask", ExecutionStatus: "not_started"})
		if _, err := d.ResolveIntercept(id, "allowed", "allow", "人工允许执行"); err != nil {
			t.Fatal(err)
		}
		if err := d.CompleteIntercept(id, "different-run", "call", "succeeded", "WRONG", false); err != nil {
			t.Fatalf("cross-run result must be a silent no-op, got %v", err)
		}
		got, err := d.GetInterceptDetail(id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Audit.Output != "" || got.Audit.ExecutionStatus != "awaiting_result" {
			t.Fatalf("cross-run result leaked into the row: %+v", got.Audit)
		}
	})

	t.Run("denied record is silent and stays not_executed", func(t *testing.T) {
		id := create(t, &InterceptAudit{RunID: "run", ToolUseID: "call", ExecutionStatus: "not_started"})
		if _, err := d.ResolveIntercept(id, "denied", "deny", "人工拒绝"); err != nil {
			t.Fatal(err)
		}
		if err := d.CompleteIntercept(id, "run", "call", "failed", "Blocked by hook", false); err != nil {
			t.Fatalf("a blocked tool_result must be a silent no-op, got %v", err)
		}
		got, err := d.GetInterceptDetail(id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Audit.ExecutionStatus != "not_executed" || got.Audit.Output != "" {
			t.Fatalf("denial was presented as executed: %+v", got.Audit)
		}
	})

	t.Run("duplicate result is silent and keeps the first output", func(t *testing.T) {
		id := create(t, &InterceptAudit{RunID: "run", ToolUseID: "call", Correlation: "exact", InitialAction: "ask", ExecutionStatus: "not_started"})
		if _, err := d.ResolveIntercept(id, "allowed", "allow", "人工允许执行"); err != nil {
			t.Fatal(err)
		}
		if err := d.CompleteIntercept(id, "run", "call", "succeeded", "first", false); err != nil {
			t.Fatal(err)
		}
		// execution_status has left awaiting_result: the second write is the
		// designed no-op, not an error.
		if err := d.CompleteIntercept(id, "run", "call", "failed", "late duplicate", false); err != nil {
			t.Fatalf("late duplicate must be a silent no-op, got %v", err)
		}
		got, err := d.GetInterceptDetail(id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Audit.Output != "first" || got.Audit.ExecutionStatus != "succeeded" {
			t.Fatalf("duplicate rewrote the audited result: %+v", got.Audit)
		}
	})

	t.Run("unknown id is silent", func(t *testing.T) {
		// A row that never existed (or was already archived) is the same class of
		// no-op: nothing to complete.
		if err := d.CompleteIntercept(-1, "run", "call", "succeeded", "x", false); err != nil {
			t.Fatalf("missing row must be a silent no-op, got %v", err)
		}
	})

	t.Run("real driver failure still surfaces", func(t *testing.T) {
		// The fix must not degrade into swallowing every error. A closed pool is a
		// genuine failure the caller (intercept.bindResult) must still log.
		dead, err := Open(testDSN(t))
		if err != nil {
			f178DBUnavailable(t, err)
		}
		if err := dead.Close(); err != nil {
			t.Fatal(err)
		}
		if err := dead.CompleteIntercept(1, "run", "call", "succeeded", "x", false); err == nil {
			t.Fatal("a real driver failure was swallowed")
		}
	})
}
