package server

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

// =====================================================================
// F98 · R57 §4.1/§4.2 的两个环丢弃提示缺陷
//
// R57 实测（独立库 artex_r57、端口 9970/9971）：
//   1. 「环丢弃提示在实时 SSE 上永不出现」——noteRingDrop() 直接 append 进 ring，
//      绕过 add()，故不经 SSE 扇出：开 SSE 后灌 700 条 → notice frames=0。
//      **唯一会被断档误导的受众（一直开着 /logs 的运维）恰恰收不到。**
//   2. 「提示数字是快照、会永久说谎」——数字写死于 Text，提示正文说「丢弃 1 行」，
//      而权威 dropped.ring=417。
//
// 本文件用 R57 的同一实测法（真的开一条 SSE、真的灌溢出）钉住两点：
// 提示必须作为一帧到达订阅者；提示不得再声称任何具体数字。
// =====================================================================

// f98SwapLogSink 把包级 logSink 换成测试自己的有界 sink，让 streamLogs/getLogs
// 走被测实例（它们都读这个包级变量）。t.Cleanup 恢复，绝不影响其它用例。
func f98SwapLogSink(t *testing.T, s *logSinkT) {
	t.Helper()
	prev := logSink
	logSink = s
	t.Cleanup(func() { logSink = prev })
}

// f98WaitForSubscriber 等 SSE handler 真的订阅上（subscribe 在 replay 之前完成），
// 否则先灌的日志会被当成历史、测不出「是否经 SSE 扇出」。
func f98WaitForSubscriber(t *testing.T, s *logSinkT) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		n := len(s.subs)
		s.mu.Unlock()
		if n > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("SSE handler 未在 3s 内订阅 logSink")
}

// TestF98RingDropNoticeReachesSSE 是缺陷 1 的端到端判据：环溢出产生的提示必须以
// 一帧 SSE 到达已经连着 /api/logs/stream 的订阅者（R57 实测 notice frames=0）。
func TestF98RingDropNoticeReachesSSE(t *testing.T) {
	tmp := &logSinkT{cap: 32, subs: map[chan LogLine]struct{}{}, out: io.Discard}
	f98SwapLogSink(t, tmp)

	srv := &Server{}
	ts := httptest.NewServer(http.HandlerFunc(srv.streamLogs))
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/logs/stream?since=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	lines := make(chan LogLine, 1024)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			raw := sc.Text()
			if !strings.HasPrefix(raw, "data: ") {
				continue
			}
			var l LogLine
			if json.Unmarshal([]byte(strings.TrimPrefix(raw, "data: ")), &l) == nil {
				lines <- l
			}
		}
		close(lines)
	}()

	f98WaitForSubscriber(t, tmp)

	// 灌溢出：写 200 条进 cap=32 的环，必然反复淘汰。
	for i := 0; i < 200; i++ {
		tmp.add(LogLine{TS: time.Now().Format(time.RFC3339), Level: "info", Tag: "engine", Text: "flood"})
	}

	notices := 0
	deadline := time.After(5 * time.Second)
	for notices == 0 {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatal("SSE 流在收到环丢弃提示前就结束了")
			}
			if l.Tag == dropNoticeTag {
				notices++
				if l.Level != "warn" {
					t.Fatalf("提示级别应为 warn，实际 %q", l.Level)
				}
				if l.Seq == 0 {
					t.Fatal("提示帧必须带 Seq，否则前端去重会把同一条提示吞掉")
				}
			}
		case <-deadline:
			ring, _, _ := tmp.Dropped()
			t.Fatalf("SSE 上收不到环丢弃提示（R57 缺陷 1 复现）：dropped.ring=%d，订阅者仍不知情", ring)
		}
	}
	// 提示必须真的进了环（不只是被扇出）——两条路径都要可见。
	tmp.mu.Lock()
	inRing := false
	for _, l := range tmp.ring {
		if l.Tag == dropNoticeTag {
			inRing = true
		}
	}
	tmp.mu.Unlock()
	if !inRing {
		t.Fatal("提示经 SSE 扇出了，却没留在环里：/api/logs 的读者仍看到断档")
	}
}

// TestF98RingDropNoticeIsIdempotentUnderRepeatedOverflow 是缺陷 1 的递归/幂等防护：
// 连续溢出多次不得无限追加提示、环不得越过 cap、Seq 必须严格递增。
func TestF98RingDropNoticeIsIdempotentUnderRepeatedOverflow(t *testing.T) {
	tmp := &logSinkT{cap: 16, subs: map[chan LogLine]struct{}{}, out: io.Discard}
	f98SwapLogSink(t, tmp)

	for round := 0; round < 20; round++ {
		for i := 0; i < 50; i++ {
			tmp.add(LogLine{TS: time.Now().Format(time.RFC3339), Level: "info", Tag: "engine", Text: "flood"})
		}
		tmp.mu.Lock()
		n := len(tmp.ring)
		notices := 0
		last := int64(0)
		ordered := true
		for _, l := range tmp.ring {
			if l.Tag == dropNoticeTag {
				notices++
			}
			if l.Seq <= last {
				ordered = false
			}
			last = l.Seq
		}
		tmp.mu.Unlock()
		if n > tmp.cap {
			t.Fatalf("round %d: 环长 %d 越过 cap=%d（提示在递归追加）", round, n, tmp.cap)
		}
		if notices > 1 {
			t.Fatalf("round %d: 环里有 %d 条提示，应为至多 1 条", round, notices)
		}
		if !ordered {
			t.Fatalf("round %d: 环内 Seq 不再严格递增", round)
		}
	}
	ring, _, _ := tmp.Dropped()
	if want := uint64(20*50 - 16); ring < want {
		t.Fatalf("dropped.ring=%d，至少应为 %d（20 轮 × 50 条 − cap）", ring, want)
	}
}

// TestF98RingDropNoticeCarriesNoStaleCount 是缺陷 2 的判据：提示正文不得再写死
// 累计丢弃数——它是创建瞬间的快照，之后每次溢出都会让它说谎（R57：正文「1 行」vs
// dropped.ring=417）。提示只能指向权威计数。
func TestF98RingDropNoticeCarriesNoStaleCount(t *testing.T) {
	tmp := &logSinkT{cap: 32, subs: map[chan LogLine]struct{}{}, out: io.Discard}
	f98SwapLogSink(t, tmp)

	for i := 0; i < 500; i++ {
		tmp.add(LogLine{TS: time.Now().Format(time.RFC3339), Level: "info", Tag: "engine", Text: "flood"})
	}
	dropped, _, _ := tmp.Dropped()
	if dropped <= 1 {
		t.Fatalf("本用例需要多次溢出才能暴露快照说谎，dropped.ring=%d", dropped)
	}

	tmp.mu.Lock()
	var text string
	for _, l := range tmp.ring {
		if l.Tag == dropNoticeTag {
			text = l.Text
		}
	}
	tmp.mu.Unlock()
	if text == "" {
		t.Fatal("环溢出后没有提示")
	}
	// 旧文案形如「…累计丢弃 1 行。」——这里断言它不再声称任何具体行数。
	if re := regexp.MustCompile(`丢弃\s*\d+\s*行`); re.MatchString(text) {
		t.Fatalf("提示仍写死具体丢弃行数（与实际 dropped.ring=%d 无关，会成为永久谎言）: %q", dropped, text)
	}
	if !strings.Contains(text, "dropped.ring") {
		t.Fatalf("提示未指向权威计数 dropped.ring，读者无从知道真实数值: %q", text)
	}
}
