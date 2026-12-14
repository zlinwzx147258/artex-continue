package db

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// TestF79CursorQueryStaysWithinBudget pins OCR 58: a cursor found in the wild is
// rejected when it exceeds 2048 bytes, but the query was embedded in the cursor
// verbatim and unbounded. Any query long enough that its base64 cursor crossed
// that limit handed the caller a cursor this same function refused — pagination
// died mid-result with "分页位置无效" on a cursor the server had just issued.
func TestF79CursorQueryStaysWithinBudget(t *testing.T) {
	// The HTTP handler caps q at 200 runes, so this is the widest input the real
	// entry point can produce; anything below must round-trip byte-for-byte or
	// live cursors would stop validating after the upgrade.
	handlerMax := strings.Repeat("宽", 200)
	if got := chatMentionCursorQuery(handlerMax); got != handlerMax {
		t.Fatalf("query within the handler cap must be preserved verbatim, got %d bytes", len(got))
	}
	for _, q := range []string{"", "example.com", "a_b", `back\slash`, "京ICP备12345678号-1"} {
		if got := chatMentionCursorQuery(q); got != q {
			t.Fatalf("chatMentionCursorQuery(%q) = %q, want unchanged", q, got)
		}
	}

	// Pathological queries must fold to a fixed-size key, and the resulting cursor
	// must stay inside the acceptance limit for every id magnitude.
	for _, q := range []string{
		strings.Repeat("x", 4096),
		strings.Repeat(`"`, 2048), // worst case for JSON escaping
		strings.Repeat("\x01", 1500),
		strings.Repeat("宽", 3000), // 3 bytes/char, still escaped as itself
	} {
		key := chatMentionCursorQuery(q)
		if key == q {
			t.Fatalf("oversized query (%d bytes) must not be embedded verbatim", len(q))
		}
		for _, id := range []int64{1, 1 << 40, 9223372036854775807} {
			blob, err := json.Marshal(chatMentionCursor{id, "finding", false, "", key})
			if err != nil {
				t.Fatal(err)
			}
			cursor := base64.RawURLEncoding.EncodeToString(blob)
			if len(cursor) > 2048 {
				t.Fatalf("generated cursor for id=%d is %d bytes, over the 2048 acceptance limit",
					id, len(cursor))
			}
		}
	}
}

// TestF79CursorQueryDistinguishesQueries guards the security property the
// literal comparison used to provide: a cursor is bound to its exact search text
// and must be refused for a different one.
func TestF79CursorQueryDistinguishesQueries(t *testing.T) {
	seen := map[string]string{}
	for _, q := range []string{
		strings.Repeat("x", 4096), strings.Repeat("x", 4097),
		strings.Repeat("x", 4096) + "y", "y" + strings.Repeat("x", 4096),
	} {
		key := chatMentionCursorQuery(q)
		if prev, dup := seen[key]; dup {
			t.Fatalf("distinct queries collided on %q: %d and %d bytes", key, len(prev), len(q))
		}
		seen[key] = q
	}
}
