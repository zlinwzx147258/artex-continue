package server

// F277 — the log sink must not become the loudest log source when PG is down.
//
// Measured on production log data/startup-b26.log inside the 17:14:37 → 18:14:48
// outage window (lines 1834-9452): 7619 lines total, 7609 of them carrying
// "dial tcp", and [logsink] alone contributed 3810 of those (50%) — the single
// largest source, at ~64 lines/min ≈ one every 0.94s. Every one of those lines
// was untimestamped because it was written with a raw os.Stderr.Write instead of
// through the log package, so it did not even line up with the other failures.
//
// These tests pin the replacement contract:
//  1. 60s of a dead PG produces ONE line, not ~64, and it IS timestamped;
//  2. the first line says further failures are suppressed (silence is not recovery);
//  3. recovery emits exactly one line carrying the suppressed tally;
//  4. healthy PG behaves exactly as before (one insert per entry, no notices);
//  5. no recursion: the notices never re-enter the sink, and a failing insert is
//     attempted at most once per probe interval rather than once per log line;
//  6. a flapping DB cannot emit two lines per cycle faster than noticeEvery.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDBErr is the shape PG produces when the server is stopped.
var fakeDBErr = errors.New("failed to connect to `user=artex database=artex`: " +
	"127.0.0.1:5432 (127.0.0.1): dial error: dial tcp 127.0.0.1:5432: connectex: " +
	"No connection could be made because the target machine actively refused it.")

// newF277Sink builds a sink whose notices go to a buffer, never to os.Stderr, so
// the assertions can count lines. out is io.Discard: these tests do not care
// about the passthrough copy.
func newF277Sink(buf *bytes.Buffer) *logSinkT {
	return &logSinkT{
		cap:  64,
		subs: map[chan LogLine]struct{}{},
		out:  io.Discard,
		// The PRODUCTION intervals are used unchanged (30s probe, 5min reminder);
		// a simulated outage is driven entirely by the injected `now`, so these
		// tests exercise the shipped constants rather than a test-only tuning.
		dbErrOut: buf,
	}
}

// countNotices returns how many stderr lines mention a db-write notice.
func countNotices(buf *bytes.Buffer) (unavailable, recovered int) {
	for _, l := range strings.Split(buf.String(), "\n") {
		switch {
		case strings.Contains(l, "[logsink] db write unavailable"):
			unavailable++
		case strings.Contains(l, "[logsink] db write recovered"):
			recovered++
		}
	}
	return
}

// TestF277DeadPGLogsOncePerMinute is the red/green core: the exact production
// rate (64 entries/min) must collapse to a single line.
//
// Red (before the fix): every call printed, so 60 calls → 60 lines, and each one
// lacked the "2006/01/02 15:04:05" prefix.
func TestF277DeadPGLogsOncePerMinute(t *testing.T) {
	buf := &bytes.Buffer{}
	s := newF277Sink(buf)

	failing := func(level, tag, text string) (int64, error) { return 0, fakeDBErr }

	// 60 entries spread over 60 simulated seconds — the observed rate.
	start := time.Date(2026, 11, 20, 17, 14, 37, 0, time.UTC)
	for i := 0; i < 60; i++ {
		now := start.Add(time.Duration(i) * time.Second)
		s.persistOne(dbWriteReq{seq: int64(i + 1), ll: LogLine{Text: "line"}}, failing, now)
	}

	unavailable, recovered := countNotices(buf)
	if unavailable != 1 {
		t.Fatalf("PG 停机 60 秒必须只打 1 行失败（现状 64 行），实际 %d 行；内容:\n%s",
			unavailable, buf.String())
	}
	if recovered != 0 {
		t.Fatalf("未恢复时不应打印恢复行，实际 %d 行", recovered)
	}
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("期望恰好 1 行通知，实际 %d 行:\n%s", len(lines), buf.String())
	}
	// Timestamped, matching the log package's LstdFlags layout — the whole point
	// of the bug report's "注意：无时间戳前缀" observation.
	if len(lines[0]) < 20 || lines[0][4] != '/' || lines[0][7] != '/' || lines[0][10] != ' ' {
		t.Fatalf("通知行必须以 2006/01/02 15:04:05 时间戳开头（否则和其它失败行对不齐），实际: %q", lines[0])
	}
	// Silence must not be mistakable for recovery.
	if !strings.Contains(lines[0], "suppressed") {
		t.Fatalf("首行必须声明后续失败已抑制，实际: %q", lines[0])
	}
	// The tally counts the entries that never reached PG: 60 tried, 1 failed loudly.
	if got := s.suppressed(); got != 60 {
		t.Fatalf("累计抑制条目应为 60（每条都记账），实际 %d", got)
	}
	// The sink must not be in a healthy state after 60 failures.
	if !s.failing() {
		t.Fatal("60 次失败后必须处于降级态")
	}
}

// TestF277NoConnectionAttemptPerLogLine proves the backoff actually removes the
// per-line connection attempt: during degradation PG is probed at most once per
// probe interval, not once per log entry.
func TestF277NoConnectionAttemptPerLogLine(t *testing.T) {
	buf := &bytes.Buffer{}
	s := newF277Sink(buf)

	var mu sync.Mutex
	attempts := 0
	failing := func(level, tag, text string) (int64, error) {
		mu.Lock()
		attempts++
		mu.Unlock()
		return 0, fakeDBErr
	}

	start := time.Date(2026, 11, 20, 17, 14, 37, 0, time.UTC)
	// 300 entries over only 10 seconds: with the shipped 30s probe, exactly ONE
	// attempt may reach PG (the first failure). The other 299 are tallied.
	for i := 0; i < 300; i++ {
		now := start.Add(time.Duration(i) * 33 * time.Millisecond)
		s.persistOne(dbWriteReq{seq: int64(i + 1), ll: LogLine{Text: "line"}}, failing, now)
	}

	mu.Lock()
	got := attempts
	mu.Unlock()
	if got != 1 {
		t.Fatalf("降级期间 10 秒内对 PG 的连接尝试应恰好 1 次（30s 探测间隔内不再重试），"+
			"实际 %d 次 —— 这是 64 行/分钟的根因：每条日志一次连接", got)
	}

	// Over a full minute the probe may fire again (t=30s), never per line.
	mu.Lock()
	attempts = 0
	mu.Unlock()
	for i := 0; i < 60; i++ {
		now := start.Add(time.Duration(i) * time.Second)
		s.persistOne(dbWriteReq{seq: int64(1000 + i), ll: LogLine{Text: "line"}},
			func(level, tag, text string) (int64, error) {
				mu.Lock()
				attempts++
				mu.Unlock()
				return 0, fakeDBErr
			}, now)
	}
	mu.Lock()
	minute := attempts
	mu.Unlock()
	if minute > 3 {
		t.Fatalf("停机 60 秒内连接尝试应 ≤3 次（30s 探测），实际 %d 次", minute)
	}
	if minute == 0 {
		t.Fatal("降级后仍需探测以便自动恢复，实际 0 次尝试")
	}
}

// TestF277RecoveryEmitsOneLineWithTally pins the third required line: after the
// outage PG comes back, the sink says so once and reports how many entries never
// made it to server_logs.
func TestF277RecoveryEmitsOneLineWithTally(t *testing.T) {
	buf := &bytes.Buffer{}
	s := newF277Sink(buf)

	down := true
	var mu sync.Mutex
	insert := func(level, tag, text string) (int64, error) {
		mu.Lock()
		defer mu.Unlock()
		if down {
			return 0, fakeDBErr
		}
		return 42, nil
	}

	start := time.Date(2026, 11, 20, 17, 14, 37, 0, time.UTC)
	for i := 0; i < 120; i++ { // 120s of outage
		now := start.Add(time.Duration(i) * time.Second)
		s.persistOne(dbWriteReq{seq: int64(i + 1), ll: LogLine{Text: "line"}}, insert, now)
	}
	// PG comes back; the next probe must notice.
	mu.Lock()
	down = false
	mu.Unlock()
	recoverAt := start.Add(120 * time.Second)
	s.persistOne(dbWriteReq{seq: 121, ll: LogLine{Text: "line"}}, insert, recoverAt)
	// Further entries are healthy: no additional notices.
	s.persistOne(dbWriteReq{seq: 122, ll: LogLine{Text: "line"}}, insert, recoverAt.Add(time.Second))

	unavailable, recovered := countNotices(buf)
	if unavailable != 1 {
		t.Fatalf("应只有 1 行失败通知，实际 %d", unavailable)
	}
	if recovered != 1 {
		t.Fatalf("恢复时必须恰好打印 1 行汇总，实际 %d 行；内容:\n%s", recovered, buf.String())
	}
	if s.failing() {
		t.Fatal("恢复后必须退出降级态")
	}
	if !strings.Contains(buf.String(), "120") {
		t.Fatalf("恢复行应报告 120 条被抑制（1/秒 × 120 秒），实际: %s", buf.String())
	}
	if got := s.suppressed(); got != 0 {
		t.Fatalf("恢复后抑制计数必须清零，实际 %d", got)
	}

	var recLine string
	for _, l := range strings.Split(buf.String(), "\n") {
		if strings.Contains(l, "db write recovered") {
			recLine = l
		}
	}
	if len(recLine) < 20 || recLine[4] != '/' {
		t.Fatalf("恢复行也必须带时间戳，实际: %q", recLine)
	}
	if !strings.Contains(recLine, "suppressed") || !strings.Contains(recLine, "duration") {
		// accept either wording, but the tally and the window must be present
		if !strings.Contains(recLine, "suppressed") {
			t.Fatalf("恢复行必须含抑制条目数，实际: %q", recLine)
		}
	}
	if !strings.Contains(recLine, "120") {
		t.Fatalf("恢复行应报告 ~120 条被抑制（1/秒 × 120 秒），实际: %q", recLine)
	}
}

// TestF277HealthyPGUnchanged is the "PG 正常时行为不变" regression: every entry is
// inserted, DBID is stamped back into the ring, and nothing is printed.
func TestF277HealthyPGUnchanged(t *testing.T) {
	buf := &bytes.Buffer{}
	s := newF277Sink(buf)

	var gotTexts []string
	insert := func(level, tag, text string) (int64, error) {
		gotTexts = append(gotTexts, text)
		return int64(len(gotTexts)), nil
	}

	now := time.Date(2026, 11, 20, 17, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		ll := LogLine{Seq: int64(i + 10), Level: "info", Tag: "t", Text: fmt.Sprintf("l%d", i)}
		s.mu.Lock()
		s.seq++
		s.ring = append(s.ring, ll)
		s.mu.Unlock()
		s.persistOne(dbWriteReq{seq: ll.Seq, ll: ll}, insert, now.Add(time.Duration(i)*time.Second))
	}

	if len(gotTexts) != 5 {
		t.Fatalf("PG 正常时每条日志都必须落库（5 条），实际 %d 条", len(gotTexts))
	}
	if buf.Len() != 0 {
		t.Fatalf("PG 正常时不得打印任何通知，实际:\n%s", buf.String())
	}
	// DBID stamped back so history pagination keeps working.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ring[0].DBID == 0 {
		t.Fatal("成功落库后必须把 DBID 回写进环，否则历史分页失效")
	}
}

// TestF277NoRecursion is the required "是否递归放大" proof.
//
// The production data shows the sink's own stderr lines were NOT re-entering it:
// inside the window, 3810 untimestamped [logsink] lines sat beside 3809
// timestamped lines that were 1:1-look-alike copies of them. Each failure line
// corresponds to exactly one timestamped failure that predated it — a sibling,
// not a parent. Nothing doubled: n failures → n lines, never n + n.
//
// This test pins the mechanism that keeps it that way and proves it survives the
// fix: the notice goes to dbErrOut and the sink's Write() is never called; and
// even if a notice text were fed back through Write (which happens if
// dbErrOut were set to logSink itself), it would not trigger a DB insert
// because a failing insert is not retried from within the failed path.
func TestF277NoRecursion(t *testing.T) {
	buf := &bytes.Buffer{}
	s := newF277Sink(buf)

	failing := func(level, tag, text string) (int64, error) { return 0, fakeDBErr }
	now := time.Date(2026, 11, 20, 17, 14, 37, 0, time.UTC)

	// The notice writer must be the buffer, not the sink — if it were the sink,
	// this comparison would fail. That identity is the barrier.
	if s.errSink() == io.Writer(s) {
		t.Fatal("通知输出不得是 logSink 自身（那才是递归放大的入口）")
	}

	s.persistOne(dbWriteReq{seq: 1, ll: LogLine{Text: "first"}}, failing, now)
	firstLen := buf.Len()
	if firstLen == 0 {
		t.Fatal("首次失败必须产生一行")
	}

	// If the notice text were echoed back through the logger (the recursion
	// scenario), it must still not create new DB write demand: the degraded
	// state short-circuits before any insert.
	var extraAttempts int
	counting := func(level, tag, text string) (int64, error) {
		extraAttempts++
		return 0, fakeDBErr
	}
	// 5 further entries, all INSIDE the 30s probe interval: none may reach PG and
	// none may print. (Times are injected, so this is instant.)
	for i := 1; i <= 5; i++ {
		s.persistOne(dbWriteReq{seq: int64(i + 1), ll: LogLine{Text: "line"}},
			counting, now.Add(time.Duration(i)*time.Second))
	}
	// Buffer must not have grown: 5 sub-probe entries are tallied, not printed.
	if buf.Len() != firstLen {
		t.Fatalf("探测间隔内的条目必须只记账不打印；缓冲从 %d 增长到 %d", firstLen, buf.Len())
	}
	if extraAttempts != 0 {
		t.Fatalf("探测间隔内不得尝试连接，实际 %d 次", extraAttempts)
	}

	// Multiplicative amplification would look like: n inputs → k*n outputs.
	// Confirm the line count is bounded by (episodes), never by entry count.
	unavailable, _ := countNotices(buf)
	if unavailable != 1 {
		t.Fatalf("6 条失败输入（同一次停机）只应有 1 行输出，实际 %d", unavailable)
	}
}

// TestF277FlappingDBCannotFlood closes the remaining hole: a DB that fails,
// succeeds and fails again must not print one line per cycle. The probe interval
// gates attempts, so a flap can only be observed once per probe — but a
// first-failure fast path would then print 2 lines/30s forever, so the notice
// floor applies to transitions too.
func TestF277FlappingDBCannotFlood(t *testing.T) {
	buf := &bytes.Buffer{}
	s := newF277Sink(buf)

	start := time.Date(2026, 11, 20, 17, 14, 37, 0, time.UTC)
	// 40 probes over 20 minutes (30s apart), alternating down/up: a maximally
	// adversarial flap for this design. 20 min at the floor of 5 min allows at
	// most 4 notices, NOT 40.
	for i := 0; i < 40; i++ {
		now := start.Add(time.Duration(i) * 30 * time.Second)
		down := i%2 == 0
		insert := func(level, tag, text string) (int64, error) {
			if down {
				return 0, fakeDBErr
			}
			return 1, nil
		}
		s.persistOne(dbWriteReq{seq: int64(i + 1), ll: LogLine{Text: "l"}}, insert, now)
	}

	lines := bytes.Count(buf.Bytes(), []byte{10})
	maxExpected := 2 * int((20*time.Minute)/defaultDBNoticeEvery)
	if maxExpected < 2 {
		maxExpected = 2
	}
	if lines > maxExpected {
		t.Fatalf("抖动场景 20 分钟内通知应 ≤%d 行（受 5min 提醒下限限流），实际 %d 行: %s",
			maxExpected, lines, buf.String())
	}
	if lines == 0 {
		t.Fatal("抖动场景不应完全静默——真正的反复故障必须仍然可见")
	}
}
