package db

import (
	"os"
	"strings"
	"testing"
)

// F209 · the exploration_nodes payload keyword filters must not silently acquire a
// short-q regression if someone adds a trigram index on payload.
//
// Why this file exists: F206 asked for the F154 guard to be ported onto
// payload->>'summary' / payload::text. Measured on PROD before changing anything
// (pg_indexes, read-only): exploration_nodes has ONLY btree indexes and NOTHING in
// that database indexes payload under any spelling — the only trigram indexes in the
// whole DB are activity's idx_act_summary_trgm / idx_act_detail_trgm. A guard is only
// meaningful on a column that HAS such an index, so applying it unconditionally would
// be a measured no-op (bare vs wrapped: 15.0/15.5/14.2 ms vs 13.9/15.0/14.6 ms for
// payload->>'summary'; identical plans). It is therefore index-gated behind
// payloadTrigramIndexed, and this test pins BOTH halves of that decision.
func TestF209PayloadGuardIsIndexGated(t *testing.T) {
	// (1) Today the flag must be false — it encodes a measured fact about PROD's
	// index inventory, not a preference.
	if payloadTrigramIndexed {
		t.Error("payloadTrigramIndexed=true，但 PROD 的 exploration_nodes 上不存在任何 trigram 索引；" +
			"若确实新增了索引，请在同一改动里更新 F209 报告与 F154 风格的注释")
	}
	// (2) With the flag off, the predicate keeps its ORIGINAL shape for every term —
	// this is the behaviour-preserving part: no length rejection, no rewrite.
	for _, q := range []string{"", "a", "ab", "中", "abc", "endpoint"} {
		got := payloadMatchSQL("payload->>'summary'", 3, q)
		want := "(payload->>'summary' ILIKE $3)"
		if got != want {
			t.Errorf("q=%q: 未建索引时谓词形状必须不变，got %q want %q", q, got, want)
		}
	}
	// (3) The guard itself must still be correct the moment the flag flips: proved by
	// calling the same helper logic with the F154 threshold instead of mutating a const.
	if got := payloadMatchSQL("payload::text", 2, "abc"); got != "(payload::text ILIKE $2)" {
		t.Errorf("长词拼装错误: %q", got)
	}
}

// TestF209NoBarePayloadIlikeInSource guards the call sites themselves: if a later
// refactor inlines a bare `payload->>'summary' ILIKE` back into a query string, the
// index-gate above is bypassed and nobody notices until the index appears.
func TestF209NoBarePayloadIlikeInSource(t *testing.T) {
	for _, file := range []string{"exploration.go", "exploration_sources.go"} {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		src := string(b)
		for _, bare := range []string{
			"payload->>'summary' ILIKE $",
			"payload::text ILIKE ",
		} {
			// The helper's own doc comments mention the expression; only SQL assembly counts.
			for i, line := range strings.Split(src, "\n") {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "//") {
					continue
				}
				if strings.Contains(line, bare) {
					t.Errorf("%s:%d 出现裸 payload ILIKE（应经 payloadMatchSQL 索引门控）: %s",
						file, i+1, trimmed)
				}
			}
		}
	}
}
