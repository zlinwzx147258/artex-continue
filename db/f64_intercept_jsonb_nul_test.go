package db

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestFirstAuditStripsNulEscape is the F64 defect regression test.
//
// The audit payload is written to intercept_pending.audit, a JSONB column. The
// audit carries captured tool output verbatim (Context[].Text is a curl/nmap
// stdout fragment), so it can contain a NUL byte. json.Marshal faithfully encodes
// that NUL as the escape \u0000, which the text-like `json` type accepts but
// `jsonb` rejects:
//
//	ERROR:  unsupported Unicode escape sequence
//	DETAIL:  \u0000 cannot be converted to text.
//
// That is exactly the production failure (8 occurrences in logfile.log), and
// unlike the writes that have a savepoint fallback this one lost the whole
// intercept row. After the fix no \u0000 escape may survive into the payload.
func TestFirstAuditStripsNulEscape(t *testing.T) {
	audit := &InterceptAudit{
		Correlation: "exact",
		InitialAction: "ask",
		ExecutionStatus: "completed",
		// A curl response body / command stdout with an embedded NUL, the shape
		// seen in the production CONTEXT lines ("Internal Server Error\u0000").
		Output: "Internal Server Error\x00\x00truncated",
		Context: []InterceptContextEntry{
			{Kind: "assistant", Text: "HTTP/1.1 500\r\n\r\nInternal Server Error\x00"},
			{Kind: "tool_use", Tool: "curl", ToolUseID: "t1", Text: "ab\x00cd"},
		},
		CapturedAt: time.Unix(0, 0).UTC(),
	}

	got, ok := firstAudit([]*InterceptAudit{audit}).([]byte)
	if !ok {
		t.Fatalf("firstAudit returned %T, want []byte", firstAudit([]*InterceptAudit{audit}))
	}
	if strings.Contains(string(got), `\u0000`) {
		t.Fatalf("audit still carries a \\u0000 escape, jsonb will reject it: %s", got)
	}
	// The payload must stay valid JSON and keep the surrounding text intact.
	var back InterceptAudit
	if err := json.Unmarshal(got, &back); err != nil {
		t.Fatalf("cleaned audit is not valid JSON: %v (%s)", err, got)
	}
	if back.Output != "Internal Server Error"+"truncated" {
		t.Errorf("Output = %q, want the NULs removed and text preserved", back.Output)
	}
	if len(back.Context) != 2 || back.Context[1].Text != "abcd" {
		t.Errorf("Context text not cleaned: %+v", back.Context)
	}
}

// TestFirstAuditKeepsLiteralEscape guards the other direction: a literal
// backslash-u0000 (the escaped-backslash form) is real text and must survive.
// jsonbClean only strips a genuine escape, i.e. one preceded by an even number
// of backslashes.
func TestFirstAuditKeepsLiteralEscape(t *testing.T) {
	audit := &InterceptAudit{
		Correlation:     "exact",
		InitialAction:   "ask",
		ExecutionStatus: "completed",
		Output:          `literal \\u0000 text`,
		CapturedAt:      time.Unix(0, 0).UTC(),
	}
	got, _ := firstAudit([]*InterceptAudit{audit}).([]byte)
	var back InterceptAudit
	if err := json.Unmarshal(got, &back); err != nil {
		t.Fatalf("not valid JSON: %v", err)
	}
	if back.Output != `literal \\u0000 text` {
		t.Errorf("literal escape was altered: %q", back.Output)
	}
}

// TestFirstAuditNilUnchanged pins the pre-existing contract: no audit means the
// column stays NULL, which the readers interpret as "legacy history".
func TestFirstAuditNilUnchanged(t *testing.T) {
	if got := firstAudit(nil); got != nil {
		t.Errorf("firstAudit(nil) = %v, want nil", got)
	}
	if got := firstAudit([]*InterceptAudit{nil}); got != nil {
		t.Errorf("firstAudit([nil]) = %v, want nil", got)
	}
}

// TestCreateInterceptPendingWithNulAuditStoresRow is the end-to-end form: the row
// must actually land, with tool_input and audit both free of the escape.
func TestCreateInterceptPendingWithNulAuditStoresRow(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	defer d.Close()

	audit := &InterceptAudit{
		Correlation:     "exact",
		InitialAction:   "ask",
		ExecutionStatus: "completed",
		Output:          "OK\x00trailing",
		Context: []InterceptContextEntry{
			{Kind: "tool_use", Tool: "curl", Text: "body\x00with\x00nuls"},
		},
		CapturedAt: time.Unix(0, 0).UTC(),
	}
	// tool_input is raw tool-call JSON carrying the same binary payload.
	input := []byte(`{"cmd":"curl -s http://x","stdout":"Internal Server Error\u0000\u0000"}`)

	id, err := d.CreateInterceptPending(0, 0, "", "agent", "curl", input, "test", audit)
	if err != nil {
		t.Fatalf("CreateInterceptPending with NUL audit failed (the defect): %v", err)
	}
	defer func() { _, _ = d.Exec(`DELETE FROM intercept_pending WHERE id=$1`, id) }()

	var auditJSON, inputJSON string
	if err := d.QueryRow(`SELECT COALESCE(audit::text,''), tool_input::text
		FROM intercept_pending WHERE id=$1`, id).Scan(&auditJSON, &inputJSON); err != nil {
		t.Fatalf("read back row %d: %v", id, err)
	}
	if strings.Contains(auditJSON, `\u0000`) {
		t.Errorf("stored audit still carries \\u0000: %s", auditJSON)
	}
	if strings.Contains(inputJSON, `\u0000`) {
		t.Errorf("stored tool_input still carries \\u0000: %s", inputJSON)
	}
	if !strings.Contains(auditJSON, "OK") || !strings.Contains(auditJSON, "trailing") {
		t.Errorf("audit text around the NUL was lost: %s", auditJSON)
	}
}
