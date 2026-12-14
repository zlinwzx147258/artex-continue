package transcript

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// TestF402SyncWarnedSuppressesLogStormAndPreservesWriteQuota verifies NC-01
// end-to-end through Writer.write():
//  1. 1st syncOnly error announces once (via OnWarn or default logger).
//  2. 2nd+ syncOnly errors are silently suppressed (neither OnWarn nor log.Printf
//     fires — closing the NC-01 fallthrough log storm & OnWarn bypass).
//  3. w.last advances on every syncOnly error (F397 UUID chain invariant).
//  4. A subsequent real write error still announces once (F399 separate quota)
//     and does NOT advance w.last.
func TestF402SyncWarnedSuppressesLogStormAndPreservesWriteQuota(t *testing.T) {
	t.Run("with_onWarn_hook", func(t *testing.T) {
		var logBuf bytes.Buffer
		prev := log.Writer()
		log.SetOutput(&logBuf)
		defer log.SetOutput(prev)

		s := NewStore(t.TempDir())
		w := s.NewWriter("f402-hook", "")

		var warned []error
		w.OnWarn(func(err error) { warned = append(warned, err) })

		var seen []Record
		var curErr error
		w.appendFn = func(_ string, recs ...Record) error {
			seen = append(seen, recs...)
			return curErr
		}

		// Three consecutive sync-only failures: only the FIRST may announce.
		curErr = fmt.Errorf("%w: transcript: sync x: eio", errSyncUnconfirmed)
		w.RecordMessage(llm.UserText("m1"), llm.Usage{})
		w.RecordMessage(llm.UserText("m2"), llm.Usage{})
		w.RecordMessage(llm.UserText("m3"), llm.Usage{})

		if len(warned) != 1 {
			t.Fatalf("OnWarn called %d times on 3 sync errors, want 1: %v", len(warned), warned)
		}
		if !errors.Is(warned[0], errSyncUnconfirmed) {
			t.Fatalf("expected errSyncUnconfirmed, got %v", warned[0])
		}
		if logBuf.Len() != 0 {
			t.Fatalf("NC-01 regression: 2nd+ sync errors bypassed OnWarn and spammed log.Printf: %q", logBuf.String())
		}
		if w.warned {
			t.Fatal("syncOnly errors must not consume w.warned quota")
		}
		// F397: w.last must advance on every syncOnly record so parent UUIDs chain cleanly.
		if len(seen) != 3 {
			t.Fatalf("expected 3 append calls, got %d", len(seen))
		}
		if seen[0].ParentUUID != "" || seen[1].ParentUUID != seen[0].UUID || seen[2].ParentUUID != seen[1].UUID {
			t.Fatalf("UUID chain broken on syncOnly: [0]=%q->%q [1]=%q->%q [2]=%q->%q",
				seen[0].ParentUUID, seen[0].UUID, seen[1].ParentUUID, seen[1].UUID, seen[2].ParentUUID, seen[2].UUID)
		}
		lastBeforeRealFail := seen[2].UUID

		// Now trigger two real write failures: first must still announce, second suppressed,
		// and w.last must NOT advance.
		curErr = errors.New("no space left on device")
		w.RecordMessage(llm.UserText("m4"), llm.Usage{})
		w.RecordMessage(llm.UserText("m5"), llm.Usage{})

		if len(warned) != 2 {
			t.Fatalf("OnWarn total=%d after real write failures, want 2 (1 sync + 1 write): %v", len(warned), warned)
		}
		if errors.Is(warned[1], errSyncUnconfirmed) {
			t.Fatalf("2nd warning should be the real write error, got %v", warned[1])
		}
		if logBuf.Len() != 0 {
			t.Fatalf("unexpected default logger output when OnWarn hook is set: %q", logBuf.String())
		}
		if seen[3].ParentUUID != lastBeforeRealFail || seen[4].ParentUUID != lastBeforeRealFail {
			t.Fatalf("real write failures must not advance w.last: m4.parent=%q m5.parent=%q want=%q",
				seen[3].ParentUUID, seen[4].ParentUUID, lastBeforeRealFail)
		}
	})

	t.Run("default_logger_no_storm", func(t *testing.T) {
		var logBuf bytes.Buffer
		prev := log.Writer()
		log.SetOutput(&logBuf)
		defer log.SetOutput(prev)

		s := NewStore(t.TempDir())
		w := s.NewWriter("f402-log", "")
		syncErr := fmt.Errorf("%w: transcript: sync y: eio", errSyncUnconfirmed)
		w.appendFn = func(_ string, _ ...Record) error { return syncErr }

		for i := 0; i < 5; i++ {
			w.RecordMessage(llm.UserText("msg"), llm.Usage{})
		}
		if n := strings.Count(logBuf.String(), "落盘未确认"); n != 1 {
			t.Fatalf("NC-01 log storm: got %d sync log lines for 5 records, want 1:\n%s", n, logBuf.String())
		}
	})
}
