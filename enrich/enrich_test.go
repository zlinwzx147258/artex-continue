package enrich

import (
	"errors"
	"io"
	"strings"
	"testing"
)

// Close must be terminal for producers: a job accepted after Close can never run
// (the workers are gone), so accepting it would report success and drop the work.
func TestEnqueueRefusedAfterClose(t *testing.T) {
	// A stopped engine: workers exit as soon as closed is signalled.
	e := &Engine{
		jobs:   make(chan job, queueSize),
		closed: make(chan struct{}),
	}
	e.Close()
	for i := 0; i < queueSize+10; i++ {
		e.enqueue(job{kind: jobDNS, id: int64(i + 1), arg: "example.com"})
	}
	if got := len(e.jobs); got != 0 {
		t.Fatalf("queued %d jobs after Close, want 0", got)
	}
}

func TestEnqueueStillAcceptsWhileOpen(t *testing.T) {
	e := &Engine{
		jobs:   make(chan job, queueSize),
		closed: make(chan struct{}),
	}
	e.enqueue(job{kind: jobHTTP, id: 7, arg: "https://example.com"})
	if got := len(e.jobs); got != 1 {
		t.Fatalf("queued %d jobs while open, want 1", got)
	}
	// Invalid input stays a no-op.
	e.enqueue(job{kind: jobHTTP, id: 0, arg: "https://example.com"})
	e.enqueue(job{kind: jobHTTP, id: 8, arg: ""})
	if got := len(e.jobs); got != 1 {
		t.Fatalf("invalid jobs were queued: %d", got)
	}
}

// logURL must keep enough of the target to identify it while dropping the query
// string: a pentest target routinely carries its credential there
// (`?token=…`), and every standard-logger line is persisted to `server_logs`
// and streamed to the /logs page by the server log sink.
func TestLogURLDropsQueryButKeepsTarget(t *testing.T) {
	leaky := []struct {
		in   string
		want string
	}{
		{"https://app.example.com/admin?token=sk-secret", "https://app.example.com/admin"},
		{"https://app.example.com/?api_key=sk-secret", "https://app.example.com/"},
		{"http://h:8080/a/b?x=1&y=2", "http://h:8080/a/b"},
		// 反斜杠/畸形 URL：url.Parse 失败也不得回显 query。
		{"https://app.example.com/%zz?token=sk-secret", "https://app.example.com/%zz?<redacted>"},
	}
	for _, c := range leaky {
		got := logURL(c.in)
		if strings.Contains(got, "sk-secret") || strings.Contains(got, "api_key") || strings.Contains(got, "y=2") {
			t.Errorf("logURL(%q) = %q，查询串仍进日志", c.in, got)
		}
		if got != c.want {
			t.Errorf("logURL(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}

	// 没有 query 的 URL 必须逐字保留（绝大多数探测都属于这一类）。
	unchanged := []string{
		"https://app.example.com/admin",
		"https://app.example.com/",
		"http://10.0.0.1:8080/login",
		"https://app.example.com/a?x=1#frag", // fragment 留下，query 去掉
	}
	for _, in := range unchanged[:3] {
		if got := logURL(in); got != in {
			t.Errorf("logURL(%q) = %q，无 query 的 URL 被改动", in, got)
		}
	}
	if got := logURL(unchanged[3]); got != "https://app.example.com/a#frag" {
		t.Errorf("logURL(%q) = %q，期望只剥离 query", unchanged[3], got)
	}
}
// A body read that fails half-way must be reported as incomplete, so doHTTP can
// refuse to publish a content length scraped from a truncated document.
func TestReadProbeBodyPartialReadIsIncomplete(t *testing.T) {
	body, truncated, err := readProbeBody(io.MultiReader(
		strings.NewReader("<html><title>半"), errReader{}))
	if !truncated {
		t.Fatal("a mid-body read error must report the body as incomplete")
	}
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read error lost: %v", err)
	}
	if len(body) == 0 {
		t.Fatal("partial bytes should still be returned for callers that want them")
	}
}

func TestReadProbeBodyCapsAndFlagsOversizeReads(t *testing.T) {
	body, truncated, err := readProbeBody(strings.NewReader(strings.Repeat("a", maxBodyBytes+10)))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !truncated || len(body) != maxBodyBytes {
		t.Fatalf("oversize read: truncated=%v len=%d want %d", truncated, len(body), maxBodyBytes)
	}
}

func TestReadProbeBodyExactCapIsComplete(t *testing.T) {
	body, truncated, err := readProbeBody(strings.NewReader(strings.Repeat("a", maxBodyBytes)))
	if err != nil || truncated || len(body) != maxBodyBytes {
		t.Fatalf("exact-cap body: len=%d truncated=%v err=%v", len(body), truncated, err)
	}
}

func TestReadProbeBodyShortBodyIsComplete(t *testing.T) {
	body, truncated, err := readProbeBody(strings.NewReader("<title>ok</title>"))
	if err != nil || truncated || string(body) != "<title>ok</title>" {
		t.Fatalf("short body: %q truncated=%v err=%v", body, truncated, err)
	}
}

// errReader fails after yielding a single byte, standing in for a connection reset
// in the middle of a response body.
type errReader struct{}

func (errReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if p[0] == 0 {
		p[0] = 'x'
	}
	return 1, io.ErrUnexpectedEOF
}
