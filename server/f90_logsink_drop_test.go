package server

import (
	"strings"
	"testing"
	"time"
)

// =====================================================================
// F90/F41 · 日志环缓冲的三处丢弃必须可见
//
// logSink 有三个"故意丢"的出口：ring 超过 cap 时丢最旧的、SSE 订阅者缓冲区满时
// 跳帧、异步 DB 通道满时丢弃。三者都不报错也不计数 —— /logs 页面出现断档时，
// 操作者无法区分"那段时间没有日志"与"日志被丢了"。F41 记录的就是"无计数"。
//
// 判据与 F84 相同：裁剪可以保留（ring 就是有界调试缓冲），但必须让下游知道。
// =====================================================================

// TestF90LogSinkRingEvictionIsVisible pins the ring eviction signal: past cap,
// the ring must carry an in-band notice and the counter must be exposed.
func TestF90LogSinkRingEvictionIsVisible(t *testing.T) {
	s := &logSinkT{cap: 4, subs: map[chan LogLine]struct{}{}}
	for i := range 10 {
		s.add(LogLine{TS: time.Now().Format(time.RFC3339), Level: "info", Text: "line"})
		_ = i
	}

	if len(s.ring) > s.cap {
		t.Fatalf("ring grew past cap: %d > %d", len(s.ring), s.cap)
	}
	ring, sub, dbWrite := s.Dropped()
	if ring == 0 {
		t.Fatalf("丢弃次数没有计数：ring 已丢 %d 行，Dropped() 仍返回 ring=0", 10-s.cap)
	}

	// The gap must be self-describing to whoever reads the log page.
	found := false
	for _, l := range s.ring {
		if l.Tag == dropNoticeTag && strings.Contains(l.Text, "丢弃") {
			found = true
			if l.Level != "warn" {
				t.Fatalf("丢弃提示的级别应为 warn，实际 %q", l.Level)
			}
		}
	}
	if !found {
		t.Fatalf("环缓冲丢弃后没有任何可见提示，/logs 页面的断档无法与“没有日志”区分: %#v", s.ring)
	}
	// 未发生的丢弃不能被计数污染。
	if sub != 0 || dbWrite != 0 {
		t.Fatalf("没有订阅者/DB 通道时不应计数：sub=%d db=%d", sub, dbWrite)
	}

	// Ring order must stay Seq-ascending after the notice is appended.
	for i := 1; i < len(s.ring); i++ {
		if s.ring[i].Seq <= s.ring[i-1].Seq {
			t.Fatalf("ring 在 %d 处不再递增: %d after %d", i, s.ring[i].Seq, s.ring[i-1].Seq)
		}
	}
}

// TestF90LogSinkSubscriberAndDBDropsAreCounted pins the other two exits.
// A full (here: unbuffered) subscriber buffer and a full DB channel both drop the
// line; the tail is allowed to skip it, but not silently.
func TestF90LogSinkSubscriberAndDBDropsAreCounted(t *testing.T) {
	s := &logSinkT{cap: 100, subs: map[chan LogLine]struct{}{}}
	blocked := make(chan LogLine) // unbuffered ⇒ every fan-out send hits default
	s.subs[blocked] = struct{}{}
	s.dbCh = make(chan dbWriteReq) // unbuffered ⇒ every DB enqueue hits default

	for range 3 {
		s.add(LogLine{TS: time.Now().Format(time.RFC3339), Level: "info", Text: "x"})
	}

	_, sub, dbWrite := s.Dropped()
	if sub != 3 {
		t.Fatalf("SSE 跳帧没有计数：want sub=3, got %d", sub)
	}
	if dbWrite != 3 {
		t.Fatalf("DB 写入丢弃没有计数：want db=3, got %d", dbWrite)
	}
}