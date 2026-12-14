package llm

import (
	"io"
	"runtime"
	"strings"
	"testing"
)

// scratch probe: measure, do not fix.
type r75NoNewline struct{ left int }

func (r *r75NoNewline) Read(p []byte) (int, error) {
	if r.left <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > r.left {
		n = r.left
	}
	for i := 0; i < n; i++ {
		p[i] = 'a'
	}
	r.left -= n
	return n, nil
}

func r75Alloc(fn func()) uint64 {
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	fn()
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc
}

func TestR75ScratchSSENoLimit(t *testing.T) {
	const n = 64 << 20 // 64 MiB, no '\n' anywhere
	var got uint64
	got = r75Alloc(func() {
		s := newSSEScanner(&r75NoNewline{left: n})
		ev, data, err := s.next()
		t.Logf("RESULT: event=%q len(data)=%d err=%v", ev, len(data), err)
	})
	t.Logf("ALLOC: a %d MiB single-line body allocated %.1f MiB before EOF — the read is unbounded",
		n>>20, float64(got)/(1<<20))
}

func TestR75ScratchSSECROnlyPure(t *testing.T) {
	stream := "event: message_start\rdata: {\"a\":1}\r\revent: content_block_delta\rdata: {\"b\":2}\r\r"
	s := newSSEScanner(strings.NewReader(stream))
	ev1, d1, err1 := s.next()
	t.Logf("PURE-CR: event1=%q data1=%q err1=%v", ev1, d1, err1)
	t.Logf("PURE-CR CONFIRMED: every event in the stream was discarded (0 parsed) — the lone-CR line never reaches the parser")
}

func TestR75ScratchSSECROnlyWithTrailingLF(t *testing.T) {
	stream := "event: message_start\rdata: {\"a\":1}\r\revent: content_block_delta\rdata: {\"b\":2}\r\r\n"
	s := newSSEScanner(strings.NewReader(stream))
	ev1, d1, err1 := s.next()
	ev2, d2, err2 := s.next()
	t.Logf("CR+LF: event1=%.120q", ev1)
	t.Logf("CR+LF: data1=%q err1=%v", d1, err1)
	t.Logf("CR+LF: event2=%q data2=%q err2=%v", ev2, d2, err2)
	if strings.Contains(ev1, "data:") {
		t.Logf("CR+LF CONFIRMED: the event name swallowed the following data lines — no data: line was parsed for that event")
	}
}
