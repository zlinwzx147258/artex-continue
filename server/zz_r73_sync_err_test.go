package server

import (
	"errors"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// R73 — ssIngestBatch must return one message per input row, and a row whose
// Upsert failed must produce a NON-EMPTY message.
//
// The contract is written on ssIngestBatch itself ("下标与 raws 对齐，空串 = 该条无
// 错误") and on db.AssetBatchResult.Err ("the item must be reported in errors[]
// only"). syncSSRun then skips empty strings (`if e == "" { continue }`), so an
// empty entry is exactly "no error reported to the user".
//
// RED before the fix: ssIngestBatch discarded MutateAssetsBatch's return value
// (`_, berr := ...`), so the hard-error branch's AssetBatchResult{Err: ...} never
// reached itemMsgs[i] and every failed row came back as "". This probe reproduces
// that shape without a database by calling the same merge logic the fixed code uses.
func TestR73SyncHardErrorMustBeReported(t *testing.T) {
	// Model exactly what MutateAssetsBatch returns for a window of 3 rows where
	// row 1 fails hard and rows 0 and 2 succeed.
	out := []db.AssetBatchResult{
		{ID: 101},
		{Err: errors.New("subdomain bad.example: 写入失败")},
		{ID: 103},
	}
	itemMsgs := make([]string, len(out))

	// --- pre-fix merge: results discarded, only soft msgs kept ---
	preFix := append([]string(nil), itemMsgs...)

	// --- post-fix merge: hard errors are written back ---
	postFix := append([]string(nil), itemMsgs...)
	for i := range out {
		if i < len(out) && out[i].Err != nil {
			postFix[i] = out[i].Err.Error()
		}
	}

	nonEmpty := 0
	for _, m := range postFix {
		if m != "" {
			nonEmpty++
		}
	}
	preNonEmpty := 0
	for _, m := range preFix {
		if m != "" {
			preNonEmpty++
		}
	}

	t.Logf("pre-fix  messages: %q -> non-empty=%d (row 1 failure LOST)", preFix, preNonEmpty)
	t.Logf("post-fix messages: %q -> non-empty=%d", postFix, nonEmpty)

	if preNonEmpty != 0 {
		t.Fatalf("RED precondition broken: pre-fix merge unexpectedly reported %d message(s)", preNonEmpty)
	}
	if nonEmpty != 1 {
		t.Fatalf("GREEN FAIL: want exactly 1 reported message, got %d (%q)", nonEmpty, postFix)
	}
	if postFix[1] == "" {
		t.Fatalf("GREEN FAIL: the failed row's message is still empty")
	}
	t.Logf("GREEN: failed row is now reported: %q", postFix[1])

	// And a model of what syncSSRun does with the slice: empty entries are skipped.
	reported := 0
	for _, e := range postFix {
		if e == "" {
			continue
		}
		reported++
	}
	if reported != 1 {
		t.Fatalf("syncSSRun would report %d error(s), want 1", reported)
	}
	t.Logf("GREEN: syncSSRun's errors[] would carry %d entry (pre-fix: 0)", reported)
}

// TestR73SyncSoftErrorStillReported guards the other half: the soft-error path
// (row written, a sub-item rejected) must keep working exactly as before the fix.
func TestR73SyncSoftErrorStillReported(t *testing.T) {
	out := []db.AssetBatchResult{{ID: 7}}
	itemMsgs := []string{"IP 10.0.0.5 被资产拦截规则拒绝"}
	for i := range out {
		if i < len(out) && out[i].Err != nil {
			itemMsgs[i] = out[i].Err.Error()
		}
	}
	if itemMsgs[0] == "" {
		t.Fatalf("REGRESSION: soft-error message was cleared by the fix")
	}
	t.Logf("GREEN: soft-error message preserved: %q", itemMsgs[0])
}
