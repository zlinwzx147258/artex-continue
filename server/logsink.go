package server

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/config"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/panicsafe"
)

// LogLine is one captured backend log entry exposed by the /api/logs endpoints.
type LogLine struct {
	Seq   int64  `json:"seq"`
	DBID  int64  `json:"db_id,omitempty"` // server_logs.id; 0 for pre-persistence entries
	TS    string `json:"ts"`
	Level string `json:"level"` // info | warn | error
	Tag   string `json:"tag"`   // the leading [tag] (pg / planner / activity / …), if any
	Text  string `json:"text"`
}

// dbWriteReq carries a log line to the async DB writer.
type dbWriteReq struct {
	seq int64
	ll  LogLine
}

// logSinkT tees the standard logger into an in-memory ring buffer and fans new
// lines out to SSE subscribers, so the UI can show a live backend log stream.
// It still passes everything through to stderr (the terminal keeps working).
type logSinkT struct {
	mu   sync.Mutex
	ring []LogLine
	cap  int
	seq  int64
	subs map[chan LogLine]struct{}
	out  io.Writer // passthrough (stderr)

	dbOnce sync.Once
	dbCh   chan dbWriteReq // buffered async channel; nil until SetDB is called

	// F41: three places drop a log line on purpose — the ring evicts the oldest
	// entry past `cap`, the SSE fan-out skips a full subscriber buffer, and the
	// DB channel drops when the async writer falls behind. None of them counted
	// anything, so the /logs page showed a gap with no way to tell "nothing was
	// logged then" from "lines were dropped". These are lifetime totals, read
	// under mu, and they never change which lines are kept. Ring eviction is
	// additionally announced in-band (noteRingDrop), so the gap is visible on the
	// page without a response-shape change; Dropped() exposes all three for
	// callers that want the counts themselves.
	ringDropped uint64
	subDropped  uint64
	dbDropped   uint64

	// F277 — degraded mode for the async DB writer.
	//
	// The writer used to report EVERY failed insert straight to stderr as an
	// untimestamped "[logsink] db write: …" line. With PG down that made the
	// component whose whole job is persisting logs the single largest source of
	// log noise in the process: 3810 of the 7619 lines inside the 17:14:37 →
	// 18:14:48 outage window (50%), ~64 lines/min ≈ one every 0.94s — while
	// every one of those lines was itself unpublishable to the /logs page.
	//
	// The fields below replace that with one line when the DB goes away, one
	// line when it comes back, and a suppressed tally in between (see
	// noteDBFailure / noteDBRecovered). They are a separate lock from mu
	// because the writer goroutine must never take mu while holding this one in
	// an order that could invert add()'s eviction path.
	dbFailMu       sync.Mutex
	dbFailing      bool
	dbFailSince    time.Time
	dbSuppressed   uint64
	dbLastNotice   time.Time
	dbLastProbe    time.Time
	dbLastRecover  time.Time
	dbNoticeEvery  time.Duration                                // min gap between failure notices (flap guard); 0 => default
	dbRecoverEvery time.Duration                                // min gap between recovery notices; 0 => default
	dbProbeEvery   time.Duration                                // retry interval while degraded; 0 => default
	dbErrOut       io.Writer                                    // failure/recovery notices; nil => os.Stderr. NEVER the sink itself.
	insertFn       func(level, tag, text string) (int64, error) // nil => pg.InsertLog
}

// F277 defaults. Both are deliberately far apart from the 0.94s the outage
// produced: the probe is the ONLY thing that touches PG while degraded, so it
// sets the recovery latency (≤30s) and the notice floor caps a flapping DB at
// two lines a minute instead of one a second.
const (
	// One probe per 30s bounds both the recovery latency and the PG load while down.
	defaultDBProbeEvery = 30 * time.Second
	// defaultDBNoticeEvery is the failure-reminder floor, and it is deliberately
	// longer than the outage window it must stay quiet through: it is the spacing
	// of the "still down" reminder during a LONG outage (hours), and at the same
	// time the flap guard that stops a DB failing/coming back at 1 Hz from
	// emitting two lines per cycle. At 5 min a 60-minute outage costs
	// 1 + 11 + 1 = 13 lines instead of the measured 3810, and a 60-second outage
	// costs exactly 1 line plus the recovery line.
	defaultDBNoticeEvery = 5 * time.Minute
	// defaultDBRecoverEvery floors recovery notices independently of the failure
	// reminder. A 60-second outage still has to report its recovery — that is the
	// line the operator actually needs — so it must NOT wait the 5 minutes a
	// reminder waits. Recovery therefore has its own clock (dbLastRecover) rather
	// than sharing dbLastNotice: sharing it made any outage shorter than
	// noticeEvery end silently, which is precisely the outage length the fix is
	// measured against.
	defaultDBRecoverEvery = 60 * time.Second
	// minRecoverSuppressed is the noise floor for the recovery line, and it is what
	// lets recovery stay loud while the flap guard stays tight. A real outage
	// suppresses hundreds or thousands of entries, so it always qualifies and the
	// operator always learns how much history is missing. A DB that flaps once per
	// probe suppresses roughly one entry per episode; announcing each of those is
	// pure noise carrying nothing actionable. Floored this way, a 120s outage
	// reports its recovery while an adversarial up/down flap does not print a
	// recovery line per cycle.
	minRecoverSuppressed = 8
)

// errSink returns the writer for degraded-mode notices. It is an explicit field
// and NOT logSink: that separation is the recursion barrier — the notice can
// never re-enter logSink.Write, so it can never trigger another failed insert.
func (s *logSinkT) errSink() io.Writer {
	if s.dbErrOut != nil {
		return s.dbErrOut
	}
	return os.Stderr
}

func (s *logSinkT) noticeEvery() time.Duration {
	if s.dbNoticeEvery <= 0 {
		return defaultDBNoticeEvery
	}
	return s.dbNoticeEvery
}

func (s *logSinkT) recoverEvery() time.Duration {
	if s.dbRecoverEvery <= 0 {
		return defaultDBRecoverEvery
	}
	return s.dbRecoverEvery
}

// recoverAllowedLocked reports whether a recovery notice may be emitted now.
// Caller holds dbFailMu. It uses its OWN clock so the 5-minute failure reminder
// floor cannot silence a short outage's recovery.
func (s *logSinkT) recoverAllowedLocked(now time.Time) bool {
	if s.dbLastRecover.IsZero() {
		return true
	}
	return now.Sub(s.dbLastRecover) >= s.recoverEvery()
}

func (s *logSinkT) probeEvery() time.Duration {
	if s.dbProbeEvery <= 0 {
		return defaultDBProbeEvery
	}
	return s.dbProbeEvery
}

// noticeAllowedLocked reports whether a notice may be emitted now. Caller holds
// dbFailMu.
func (s *logSinkT) noticeAllowedLocked(now time.Time) bool {
	if s.dbLastNotice.IsZero() {
		return true
	}
	return now.Sub(s.dbLastNotice) >= s.noticeEvery()
}

// allowDBAttempt decides whether this entry may touch PG at all.
//
// Healthy: always yes (identical to the old behaviour). Degraded: only once per
// probeEvery — between probes the entry is counted and skipped, so a dead PG
// sees ~2 connection attempts/min instead of one per log line. The first
// attempt after entering degraded mode is suppressed for one interval so the
// failure that caused the degrade is not immediately re-probed.
func (s *logSinkT) allowDBAttempt(now time.Time) bool {
	s.dbFailMu.Lock()
	defer s.dbFailMu.Unlock()
	if !s.dbFailing {
		return true
	}
	if now.Sub(s.dbLastProbe) < s.probeEvery() {
		return false
	}
	s.dbLastProbe = now
	return true
}

// noteSuppressed counts one entry skipped because PG is known to be down.
func (s *logSinkT) noteSuppressed() {
	s.dbFailMu.Lock()
	s.dbSuppressed++
	s.dbFailMu.Unlock()
}

// noteDBFailure records a failed insert and reports whether a notice was
// emitted. The FIRST failure of an episode always logs — once — with a
// timestamp so it matches every other line in the file, and it says the rest are
// suppressed so the operator does not read the silence as recovery.
//
// The flap guard (dbLastNotice) is what keeps the guarantee quantitative: a DB
// that fails, comes back for a moment and fails again cannot emit two notices
// per cycle at 1 Hz, because notices are floored to one per noticeEvery.
func (s *logSinkT) noteDBFailure(err error, now time.Time) bool {
	s.dbFailMu.Lock()
	defer s.dbFailMu.Unlock()
	s.dbSuppressed++
	wasFailing := s.dbFailing
	// Notice floor. dbLastNotice is zero at start, so the first failure of an
	// episode is always eligible. While failing, only the periodic reminder gets
	// through — that is what turns 64 lines/min into one line.
	//
	// The floor also covers TRANSITIONS, deliberately. A first-failure fast path
	// looked more informative, but it is the flap hole: PG answering one probe and
	// failing the next grants a transition every probe interval (2 lines/min
	// forever) with no suppression tally that ever settles. Since dbLastNotice is
	// stamped by both notes, any second notice within noticeEvery — reminder or
	// transition — is dropped, which bounds ANY pattern to 2 lines/min.
	if !s.noticeAllowedLocked(now) {
		s.dbFailing = true
		if !wasFailing {
			s.dbFailSince = now
		}
		s.dbLastProbe = now
		return false
	}
	s.dbFailing = true
	if !wasFailing {
		s.dbFailSince = now
	}
	s.dbLastNotice = now
	s.dbLastProbe = now
	_, _ = fmt.Fprintf(s.errSink(),
		"%s [logsink] db write unavailable: %v (further failures suppressed; "+
			"retrying every %s, suppressed count reported on recovery)\n",
		now.Format("2006/01/02 15:04:05"), err, s.probeEvery())
	return true
}

// noteDBRecovered clears degraded mode and emits the single recovery line with
// the tally the operator needs to know how much of the log history is missing
// from server_logs. Returns the suppressed count it reported (0 when healthy).
func (s *logSinkT) noteDBRecovered(now time.Time) uint64 {
	s.dbFailMu.Lock()
	defer s.dbFailMu.Unlock()
	if !s.dbFailing {
		return 0
	}
	suppressed := s.dbSuppressed
	dur := now.Sub(s.dbFailSince)
	// Degraded mode always ends — the DB just answered, so the next entry must be
	// inserted rather than tallied.
	s.dbFailing = false
	s.dbSuppressed = 0
	s.dbFailSince = time.Time{}
	s.dbLastProbe = time.Time{}
	// F277 flap guard, recovery side. A maximally adversarial flap — up, down, up,
	// down, one probe each — would otherwise print a failure line AND a recovery
	// line per 30s probe forever. Two separate conditions filter that without
	// muting real recoveries:
	//
	//  1. The recovery floor (dbLastRecover, recoverEvery). At most one recovery
	//     line per recoverEvery, and it runs on its own clock so the 5-minute
	//     failure-reminder floor cannot silence a short outage's recovery.
	//  2. The suppressed floor (minRecoverSuppressed). An episode that suppressed
	//     fewer than that many entries lost almost nothing, so its recovery line
	//     carries nothing an operator can act on. This is what keeps a flapping DB
	//     quiet even when it does clear condition 1.
	//
	// dbLastNotice is NOT cleared on recovery on purpose: clearing it would hand
	// the next failure a fresh eligibility slot and re-open the flap hole above
	// (2 lines per probe cycle instead of 1 per noticeEvery).
	shouldNotice := suppressed >= minRecoverSuppressed && s.recoverAllowedLocked(now)
	if shouldNotice {
		s.dbLastRecover = now
		_, _ = fmt.Fprintf(s.errSink(),
			"%s [logsink] db write recovered: %d entries suppressed during %s\n",
			now.Format("2006/01/02 15:04:05"), suppressed, dur.Round(time.Second))
	}
	return suppressed
}

// suppressed reports the running tally since the last recovery (0 when
// healthy). Exposed for the regression test and for the recovery notice.
func (s *logSinkT) suppressed() uint64 {
	s.dbFailMu.Lock()
	defer s.dbFailMu.Unlock()
	return s.dbSuppressed
}

// failing reports whether the DB writer is currently in degraded mode.
func (s *logSinkT) failing() bool {
	s.dbFailMu.Lock()
	defer s.dbFailMu.Unlock()
	return s.dbFailing
}

// dropNoticeTag marks the in-band eviction notice so it can be recognised (and
// re-armed) without a parallel flag that could drift from the ring's contents.
const dropNoticeTag = "logsink-drop"

// noteRingDropLocked inserts the in-band "lines were discarded" notice when the
// ring does not already carry one, and returns it so the caller can fan it out.
// Caller holds s.mu and has already incremented ringDropped.
//
// Re-armed by absence, not by a watermark: a one-shot notice is itself evicted
// after `cap` more writes, which is exactly when a long-evicting ring needs the
// note most. Absence-triggering costs at most one line per `cap` writes, and the
// notice then sits at the tail where eviction reaches it last.
//
// fix F98/R57-1 — why it no longer writes the ring itself, and why that is not
// recursive. add() is the ONLY caller, from the branch that has just evicted, and
// this function never calls add() (nor Write/log.Printf): it allocates a Seq,
// appends once when absent, and trims arithmetically. The notice it returns is
// fanned out and persisted by add() at its own top level, under the same
// select-default rule as any other line, so there is no call chain back into the
// eviction path and no way to send on a channel that unsub() is closing. Ring
// growth stays bounded too: at most ONE notice exists in the ring at a time, so
// each add() appends at most one extra entry and the cap holds.
//
// fix F98/R57-2 — the text no longer carries a cumulative count. The old wording
// ("累计丢弃 N 行") froze the counter value at the moment the notice was created;
// because the notice survives in the ring while every later overflow keeps
// incrementing ringDropped, a long spill left it claiming "1 行" next to an
// authoritative dropped.ring=417. Refreshing it in place does not help: the
// subscribers that already hold the frame would keep the stale number, and
// re-emitting on every eviction would add one frame per dropped line — a notice
// storm during exactly the overload it describes. So the notice states the fact
// and points at the live counter instead of asserting a number.
func (s *logSinkT) noteRingDropLocked() *LogLine {
	for i := range s.ring {
		if s.ring[i].Tag == dropNoticeTag {
			return nil
		}
	}
	s.seq++
	notice := LogLine{
		Seq:   s.seq,
		TS:    time.Now().Format(time.RFC3339),
		Level: "warn",
		Tag:   dropNoticeTag,
		Text: fmt.Sprintf("日志环形缓冲已满（上限 %d 行），最旧的日志已被丢弃："+
			"累计丢弃行数以 /api/logs 的 dropped.ring 为准（此处不写死数字，避免成为过期快照）。"+
			"更早的记录请用「加载更早日志」从数据库读取。", s.cap),
	}
	s.ring = append(s.ring, notice)
	// The notice itself occupies a slot; keep the ring at cap.
	//
	// fix F104: the trim below discards real entries too, so it must be counted.
	// This append happens in the very same call as the eviction that produced the
	// notice, so on a ring already at cap the aggregate trim is len+1: the notice
	// displaces one more line than the bare add() did. Leaving it uncounted made
	// Dropped().ring report less than seq - len(ring) — measured 3968 vs the true
	// 4092 over 4000 adds at cap=32, i.e. one line lost per notice (124 of them,
	// one per cap writes). The read path presents dropped.ring as the authoritative
	// number ("累计丢弃行数以 /api/logs 的 dropped.ring 为准" — the notice's own
	// text), so an undercount is what an operator would trust and be wrong about.
	// Counting here is exact rather than a second eviction: the same entries are
	// still trimmed once, only the tally changes.
	if len(s.ring) > s.cap {
		s.ringDropped += uint64(len(s.ring) - s.cap)
		s.ring = s.ring[len(s.ring)-s.cap:]
	}
	return &notice
}

// Dropped reports lifetime log lines discarded by the sink: ring evictions,
// skipped SSE subscribers and DB-writer drops. Exposed so the read path can own
// up to a gap instead of presenting the ring as a complete history.
func (s *logSinkT) Dropped() (ring, sub, dbWrite uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ringDropped, s.subDropped, s.dbDropped
}

var logSink = &logSinkT{cap: 3000, subs: map[chan LogLine]struct{}{}, out: os.Stderr}

// StartLogCapture redirects the standard log package through the in-memory sink
// (still writing to stderr). Call once at startup, as early as possible.
func StartLogCapture() { log.SetOutput(logSink) }

// SetDB wires a postgres DB into the sink once (idempotent). It:
//  1. Restores the last 100 log rows from DB into the ring so the /logs page
//     shows history immediately after restart.
//  2. Starts an async goroutine that persists every subsequent log line to DB.
func (s *logSinkT) SetDB(ctx context.Context, pg *db.DB) {
	if pg == nil {
		return
	}
	s.dbOnce.Do(func() {
		ch := make(chan dbWriteReq, 2000)
		s.mu.Lock()
		s.dbCh = ch
		s.mu.Unlock()

		// Restore last 100 rows from DB → prepend to ring as history context.
		// The restore is redacted too: rows written before this pass existed
		// (or by an older build) are still in the table, and the live endpoints
		// replay restored lines to the browser. Redacting on the way in also
		// makes the /api/logs SSE tail safe for pre-existing history without
		// touching the read path. Masking is idempotent, so re-masking an
		// already-masked row is a no-op.
		if logs, err := pg.RecentLogs(100); err == nil && len(logs) > 0 {
			s.mu.Lock()
			// Restored history is PREPENDED to the ring, so it must also carry the
			// LOWEST seq numbers: ring order and Seq order have to agree. Assigning
			// the restored rows s.seq+1.. instead made ring order history→live while
			// Seq order ran live→history. That broke recent(since) three ways: the
			// items came back mis-ordered, the returned cursor (s.seq, the maximum)
			// then filtered out every startup-period line on the next poll (their
			// Seq <= since), and with len(ring) > limit the truncation kept the
			// startup tail while silently dropping the restored head. Shift the
			// existing entries up by len(logs) and number the restored rows from 1.
			shift := int64(len(logs))
			for i := range s.ring {
				s.ring[i].Seq += shift
			}
			restored := make([]LogLine, 0, len(logs))
			for i, l := range logs {
				restored = append(restored, LogLine{
					Seq:   int64(i) + 1,
					DBID:  l.ID,
					TS:    l.CreatedAt.Format(time.RFC3339),
					Level: l.Level,
					Tag:   l.Tag,
					Text:  config.RedactText(l.Text),
				})
			}
			s.seq += shift
			// Prepend history before any in-memory startup logs already in ring.
			s.ring = append(restored, s.ring...)
			if len(s.ring) > s.cap {
				s.ring = s.ring[len(s.ring)-s.cap:]
			}
			s.mu.Unlock()
		}

		// Async writer: picks from channel and inserts into server_logs.
		// Uses os.Stderr directly to report errors and avoids recursive log calls.
		go func() {
			// R218: without this barrier an unrecovered panic here killed the whole
			// process, and it is reached by ordinary data shapes rather than by exotic
			// ones — the body unmarshals nothing, but it reads the ring under s.mu and
			// indexes s.ring[i], and the producers above send on `ch` from every
			// log.Printf line in the process.
			//
			// Recover-then-exit, NOT recover-then-continue: this goroutine is the only
			// consumer of `ch`, so once its state is in doubt nothing may retry the
			// loop. Exiting is also what the existing `!ok` (channel closed) path
			// already does, so the observable end state is the same one the design
			// already has — producers use a non-blocking send, so they cannot wedge
			// waiting for a consumer that is gone; they just count dbDropped.
			defer panicsafe.Recover("logsink")
			insert := s.insertFn
			if insert == nil {
				insert = pg.InsertLog
			}
			for {
				select {
				case req, ok := <-ch:
					if !ok {
						return
					}
					s.persistOne(req, insert, time.Now())
				case <-ctx.Done():
					return
				}
			}
		}()
	})
}

// persistOne performs the DB write for a single entry under the F277 degraded
// policy. Split out of the goroutine so the policy is testable without a live
// PostgreSQL: the insert function is a parameter, and `now` is injected.
//
// Behaviour, in order:
//  1. While degraded, only a probe-interval attempt reaches PG; every other
//     entry is tallied and skipped (no connection, no stderr line).
//  2. A failed attempt logs AT MOST one line per episode, timestamped, to a
//     writer that is never this sink — the recursion barrier.
//  3. A successful attempt ends the episode with a single recovery line
//     carrying the suppressed tally and the outage duration.
//
// Returns nothing on purpose: the old code's error was invisible to callers but
// this function must not hand an error back to anything that logs.
func (s *logSinkT) persistOne(req dbWriteReq, insert func(level, tag, text string) (int64, error), now time.Time) {
	if !s.allowDBAttempt(now) {
		s.noteSuppressed()
		return
	}
	id, err := insert(req.ll.Level, req.ll.Tag, req.ll.Text)
	if err != nil {
		s.noteDBFailure(err, now)
		return
	}
	// A successful insert ends degraded mode. The recovery line carries the tally
	// so the operator learns how much of the history is missing from server_logs.
	s.noteDBRecovered(now)
	// Stamp DBID back into the ring entry so history pagination works.
	s.mu.Lock()
	for i := range s.ring {
		if s.ring[i].Seq == req.seq {
			s.ring[i].DBID = id
			break
		}
	}
	s.mu.Unlock()
}

// Write implements io.Writer for the log package: one call per log.Printf line.
//
// The stderr copy is deliberately written verbatim (the local terminal is the
// operator's own console, and keeping it byte-identical means no existing
// log-scraping or terminal workflow changes). Only the copies that leave the
// process — the in-memory ring, the `server_logs` table and the SSE stream to
// the browser — are redacted, in parseLog below.
func (s *logSinkT) Write(p []byte) (int, error) {
	_, _ = s.out.Write(p) // keep the terminal output
	line := strings.TrimRight(string(p), "\n")
	if strings.TrimSpace(line) != "" {
		s.add(parseLog(line))
	}
	return len(p), nil
}

func (s *logSinkT) add(l LogLine) {
	s.mu.Lock()
	s.seq++
	l.Seq = s.seq
	s.ring = append(s.ring, l)
	// fix F98/R57-1: the eviction notice is appended to the ring AND fanned out /
	// persisted by this function, exactly like the line that triggered it. It used
	// to be written into the ring behind add()'s back, so it never reached the SSE
	// stream — the one audience the notice exists for (an operator watching /logs
	// while the ring overflows) was the one that could not see it. See
	// noteRingDropLocked for why this cannot recurse.
	fanout := []LogLine{l}
	if len(s.ring) > s.cap {
		// F41: eviction is the intended policy for a debugging ring buffer, but
		// it used to be invisible. Count it so the read path can say so.
		s.ringDropped += uint64(len(s.ring) - s.cap)
		s.ring = s.ring[len(s.ring)-s.cap:]
		if notice := s.noteRingDropLocked(); notice != nil {
			fanout = append(fanout, *notice)
		}
	}
	ch := s.dbCh
	// Deliver while still holding mu: unsub() deletes and closes under the same
	// lock, so the two are mutually exclusive. Sending to a snapshot taken after
	// Unlock() can race with that close and panic with "send on closed channel"
	// (the non-blocking select only guards a full buffer, not a closed channel) —
	// and this runs on background goroutines where a panic kills the process.
	// Sends stay non-blocking, so the critical section remains bounded.
	for _, line := range fanout {
		for sub := range s.subs {
			select {
			case sub <- line:
			default:
				// F41: a slow SSE client missed this line; the live tail is allowed to
				// skip frames, but it must not look like the stream had no gap.
				s.subDropped++
			}
		}
	}
	s.mu.Unlock()

	// Async DB write (non-blocking; drops if channel is full under extreme load).
	if ch != nil {
		for _, line := range fanout {
			select {
			case ch <- dbWriteReq{seq: line.Seq, ll: line}:
			default:
				// F41: the line will never reach server_logs, so the persisted history
				// is missing it. Count it: this is the only signal that the DB log and
				// the ring disagree.
				s.mu.Lock()
				s.dbDropped++
				s.mu.Unlock()
			}
		}
	}
}

// recent returns ring lines with Seq > since (capped to limit), and the latest seq.
func (s *logSinkT) recent(since int64, limit int) (lines []LogLine, cursor int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cursor = s.seq
	if limit <= 0 || limit > s.cap {
		limit = s.cap
	}
	for _, l := range s.ring {
		if l.Seq > since {
			lines = append(lines, l)
		}
	}
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	return lines, cursor
}

func (s *logSinkT) subscribe() (<-chan LogLine, func()) {
	ch := make(chan LogLine, 256)
	s.mu.Lock()
	s.subs[ch] = struct{}{}
	s.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			s.mu.Lock()
			delete(s.subs, ch)
			// Close under the same lock add() sends under; closing after Unlock()
			// could interleave with an in-flight send and panic. The SSE consumer
			// selects on `l, ok := <-ch` and returns on !ok, so close is required
			// for a detached subscriber to be reclaimed promptly.
			close(ch)
			s.mu.Unlock()
		})
	}
}

// parseLog pulls a level + [tag] out of a standard-logger line; the timestamp is
// the capture time (RFC3339).
//
// Text is redacted here, at the single funnel every captured line passes
// through, so the ring, `server_logs` and the SSE stream all see the same
// masked text. log.SetOutput(logSink) captures EVERY standard-logger line —
// including ones that echo a DSN, a request header dump or a probed URL whose
// query string carries a token — and until this pass existed all three sinks
// stored and broadcast them verbatim.
//
// Level and tag are derived from the RAW text so masking can never reclassify a
// line (`levelOf` keys off words like 失败/error) or drop the leading [tag].
// config.RedactText is the text-mode primitive behind config.Redact: each pass
// is guarded by one byte scan, and a normal line (`[planner] 步骤 3/7 完成`)
// returns unchanged after those scans.
func parseLog(line string) LogLine {
	msg := line
	// strip the "2006/01/02 15:04:05" LstdFlags prefix if present
	if len(msg) >= 20 && msg[4] == '/' && msg[7] == '/' && msg[10] == ' ' {
		msg = strings.TrimSpace(msg[19:])
	}
	tag := ""
	if strings.HasPrefix(msg, "[") {
		if i := strings.IndexByte(msg, ']'); i > 1 {
			tag = msg[1:i]
		}
	}
	level := levelOf(msg)
	return LogLine{TS: time.Now().Format(time.RFC3339), Level: level, Tag: tag, Text: config.RedactText(msg)}
}

func levelOf(msg string) string {
	low := strings.ToLower(msg)
	for _, k := range []string{"fatal", "panic", "error", "err:", "失败", "丢弃", "拒绝", "✕", "不可达"} {
		if strings.Contains(low, k) {
			return "error"
		}
	}
	for _, k := range []string{"warn", "disabled", "禁用", "skip", "stopped", "⚠", "重试"} {
		if strings.Contains(low, k) {
			return "warn"
		}
	}
	return "info"
}
