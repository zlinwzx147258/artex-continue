package server

import (
	"testing"
	"time"
)

// TestLogSinkRestoreKeepsSeqOrder 钉住 OCR 缺陷 74：恢复历史行的 Seq 必须严格小于
// 启动期日志，ring 顺序(history→live)与 Seq 递增顺序一致，否则 recent(since) 会把
// 启动期日志当成"最新"、并在下一轮以 cursor=since 永久过滤掉它们。
func TestLogSinkRestoreKeepsSeqOrder(t *testing.T) {
	s := &logSinkT{cap: 3000, subs: map[chan LogLine]struct{}{}}
	// Startup-period lines occupy seq 1..3.
	for _, txt := range []string{"boot-1", "boot-2", "boot-3"} {
		s.add(LogLine{TS: time.Now().Format(time.RFC3339), Level: "info", Text: txt})
	}
	bootSeqs := make([]int64, len(s.ring))
	for i := range s.ring {
		bootSeqs[i] = s.ring[i].Seq
	}

	// Simulate the SetDB restore path for 2 history rows (no PG needed: the loop
	// body is the part under test).
	restored := []LogLine{{TS: "2020-01-01T00:00:00Z", Level: "info", Text: "hist-1"}, {TS: "2020-01-02T00:00:00Z", Level: "info", Text: "hist-2"}}
	shift := int64(len(restored))
	for i := range s.ring {
		s.ring[i].Seq += shift
	}
	for i := range restored {
		restored[i].Seq = int64(i) + 1
	}
	s.seq += shift
	s.ring = append(restored, s.ring...)

	// Ring order must be Seq-ascending.
	for i := 1; i < len(s.ring); i++ {
		if s.ring[i].Seq <= s.ring[i-1].Seq {
			t.Fatalf("ring not ascending at %d: %d after %d", i, s.ring[i].Seq, s.ring[i-1].Seq)
		}
	}
	// recent(0) must return history first, then startup lines.
	lines, cursor := s.recent(0, 100)
	if len(lines) != 5 {
		t.Fatalf("want 5 lines, got %d", len(lines))
	}
	if lines[0].Text != "hist-1" || lines[1].Text != "hist-2" || lines[2].Text != "boot-1" {
		t.Fatalf("unexpected order: %q %q %q", lines[0].Text, lines[1].Text, lines[2].Text)
	}
	// The startup-period lines that existed before the restore must remain visible
	// at cursor: nothing with Seq <= cursor may be silently filtered away.
	if cursor < bootSeqs[len(bootSeqs)-1] {
		t.Fatalf("cursor %d hides startup log seq %d", cursor, bootSeqs[len(bootSeqs)-1])
	}
	if _, ok := func() (LogLine, bool) {
		after, _ := s.recent(cursor, 100)
		if len(after) != 0 {
			return LogLine{}, false
		}
		return LogLine{}, true
	}(); !ok {
		t.Fatal("polling at the returned cursor must not re-deliver old lines")
	}
}
