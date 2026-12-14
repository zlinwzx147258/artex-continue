package server

import (
	"strings"
	"testing"
)

// F50: server/sync_scopesentry.go discarded all four AddScope results, so a company
// whose scope write failed synced its assets with no attribution and left no trace
// anywhere — HTTP 200 with an empty "warnings" list. scopeWriteWarnings is the pure
// "make it visible" step; these tests pin both directions: a failure must show up,
// and a healthy write must stay exactly as silent/unchanged as before the fix.
func TestF69ScopeWriteWarningsSurfacesFailures(t *testing.T) {
	if got := scopeWriteWarnings("acme", 0, []string{"insert 失败: 连接断开"}); len(got) != 1 {
		t.Fatalf("范围写入失败必须产生 1 条 warning，得到 %v", got)
	} else if !strings.Contains(got[0], "acme") || !strings.Contains(got[0], "连接断开") {
		t.Fatalf("warning 应同时带上公司与原始错误，得到 %q", got[0])
	}

	// Multiple storage errors collapse into one line rather than flooding the response.
	got := scopeWriteWarnings("acme", 0, []string{"e1", "e2"})
	if len(got) != 1 || !strings.Contains(got[0], "e1") || !strings.Contains(got[0], "e2") {
		t.Fatalf("多条存储错误应合并为一条 warning，得到 %v", got)
	}

	// Invalid roots alone (no storage error) still warn: those roots never became scope.
	got = scopeWriteWarnings("acme", 2, nil)
	if len(got) != 1 || !strings.Contains(got[0], "2") {
		t.Fatalf("无效取值数应产生 warning，得到 %v", got)
	}

	// Storage error dominates the invalid count (it means nothing landed at all).
	got = scopeWriteWarnings("acme", 2, []string{"boom"})
	if len(got) != 1 || !strings.Contains(got[0], "boom") {
		t.Fatalf("有存储错误时应优先报存储错误，得到 %v", got)
	}
}

// The no-regression half: a clean AddScope (skipped>0 is NORMAL on re-sync) must add
// no warning at all, so an existing healthy sync keeps the identical response body.
func TestF69ScopeWriteWarningsStaysSilentWhenClean(t *testing.T) {
	if got := scopeWriteWarnings("acme", 0, nil); got != nil {
		t.Fatalf("干净的范围写入不得产生 warning，得到 %v", got)
	}
	if got := scopeWriteWarnings("acme", 0, []string{}); got != nil {
		t.Fatalf("空的错误切片不得产生 warning，得到 %v", got)
	}
}
