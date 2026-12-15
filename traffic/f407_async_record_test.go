package traffic

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/safedial"
)

func TestF407SinkResponseDoesNotBlockWhenWriteLockHeld(t *testing.T) {
	tr, err := Open(t.TempDir(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()

	tr.wmu.Lock()
	locked := true
	defer func() {
		if locked {
			tr.wmu.Unlock()
		}
	}()

	s := &sink{t: tr}
	const count = 20

	start := time.Now()
	for i := 0; i < count; i++ {
		reqBody := []byte(fmt.Sprintf(`{"seq":%02d,"kind":"req"}`, i))
		respBody := []byte(fmt.Sprintf(`{"seq":%02d,"kind":"resp"}`, i))
		f := newFlow("async.example.com", http.MethodPost, fmt.Sprintf("/item/%d", i), reqBody, respBody)
		s.Response(f)
		// Mutate the original Flow immediately after sink.Response returns to prove
		// snapshotFlow made immutable deep copies with no slice/header aliasing.
		for j := range reqBody {
			reqBody[j] = 'X'
		}
		for j := range respBody {
			respBody[j] = 'Y'
		}
		f.Response.Header.Set("Content-Type", "mutated/content-type")
	}
	elapsed := time.Since(start)
	if elapsed >= 50*time.Millisecond {
		t.Fatalf("20 sink.Response calls blocked while wmu was held: elapsed=%v, want < 50ms", elapsed)
	}

	// While reclaiming is active, read queries must NOT stall waiting for pendingRec.
	tr.reclaiming.Store(true)
	qStart := time.Now()
	if _, _, err := tr.Page(PageQuery{RespMin: -1, RespMax: -1}, 0, 10); err != nil {
		tr.reclaiming.Store(false)
		t.Fatalf("Page during reclaim: %v", err)
	}
	if _, err := tr.Search("async.example.com", 0, 10); err != nil {
		tr.reclaiming.Store(false)
		t.Fatalf("Search during reclaim: %v", err)
	}
	if _, err := tr.Hosts(); err != nil {
		tr.reclaiming.Store(false)
		t.Fatalf("Hosts during reclaim: %v", err)
	}
	qElapsed := time.Since(qStart)
	tr.reclaiming.Store(false)
	if qElapsed >= 50*time.Millisecond {
		t.Fatalf("read queries stalled during reclaim: elapsed=%v, want < 50ms", qElapsed)
	}

	locked = false
	tr.wmu.Unlock()

	deadline := time.Now().Add(5 * time.Second)
	for tr.pendingRec.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if pending := tr.pendingRec.Load(); pending != 0 {
		t.Fatalf("pendingRec=%d after unlock drain, want 0", pending)
	}

	gotCount, err := tr.Count()
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if gotCount != count {
		t.Fatalf("flushed count=%d, want %d", gotCount, count)
	}

	rows, err := tr.Search("async.example.com", 0, 50)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(rows) != count {
		t.Fatalf("Search rows=%d, want %d", len(rows), count)
	}
	reqRaw, respRaw, err := tr.Get(rows[0].ID)
	if err != nil {
		t.Fatalf("Get(%s): %v", rows[0].ID, err)
	}
	if !strings.Contains(reqRaw, `"kind":"req"`) || strings.Contains(reqRaw, "XXXX") {
		t.Fatalf("request snapshot was mutated after sink.Response returned:\n%s", reqRaw)
	}
	if !strings.Contains(respRaw, `"kind":"resp"`) || strings.Contains(respRaw, "YYYY") || strings.Contains(respRaw, "mutated/content-type") {
		t.Fatalf("response snapshot was mutated after sink.Response returned:\n%s", respRaw)
	}
}

func TestF407AsyncRecordQueueDropsGracefullyWhenFull(t *testing.T) {
	tr, err := Open(t.TempDir(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = tr.Close()
		}
	}()

	tr.wmu.Lock()
	locked := true
	defer func() {
		if locked {
			tr.wmu.Unlock()
		}
	}()

	total := cap(tr.recCh) + 64
	start := time.Now()
	for i := 0; i < total; i++ {
		tr.enqueueRecord(newFlow("flood.example.com", http.MethodGet, fmt.Sprintf("/flood/%d", i), nil, []byte("ok")))
	}
	elapsed := time.Since(start)
	if elapsed >= 200*time.Millisecond {
		t.Fatalf("enqueueRecord(%d) blocked on full queue: elapsed=%v, want < 200ms", total, elapsed)
	}
	if dropped := tr.droppedRec.Load(); dropped <= 0 {
		t.Fatalf("droppedRec=%d, want > 0 when exceeding queue capacity %d", dropped, cap(tr.recCh))
	}
	if tr.lastDropLog.Load() == 0 {
		t.Fatal("expected throttled drop warning timestamp to be recorded")
	}

	locked = false
	tr.wmu.Unlock()

	closeStart := time.Now()
	closed = true
	if err := tr.Close(); err != nil {
		t.Fatalf("Close after full queue failed: %v", err)
	}
	if closeElapsed := time.Since(closeStart); closeElapsed >= 2*time.Second {
		t.Fatalf("Close stalled draining buffered records: elapsed=%v, want < 2s", closeElapsed)
	}
}

func TestF407ProxyRespondsImmediatelyWhileReclaimHoldsLock(t *testing.T) {
	t.Setenv(safedial.AllowSensitiveEnv, "")
	t.Setenv(safedial.StrictEnv, "")

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("f407-proxy-ok:" + r.URL.Path))
	}))
	defer backend.Close()

	addr := f402FreeLoopbackAddr(t)
	tr, err := Open(t.TempDir(), addr)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = tr.Start() }()
	defer tr.Close()

	// Wait until the MITM proxy listener accepts TCP connections.
	deadline := time.Now().Add(3 * time.Second)
	for {
		c, dialErr := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if dialErr == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("proxy did not start listening on %s: %v", addr, dialErr)
		}
		time.Sleep(20 * time.Millisecond)
	}

	proxyURL, err := url.Parse(tr.ProxyAddr())
	if err != nil {
		t.Fatalf("parse ProxyAddr %q: %v", tr.ProxyAddr(), err)
	}
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   2 * time.Second,
	}

	// Simulate startup/background reclaim holding wmu for minutes.
	tr.wmu.Lock()
	locked := true
	defer func() {
		if locked {
			tr.wmu.Unlock()
		}
	}()

	start := time.Now()
	resp, err := client.Get(backend.URL + "/reclaim-probe")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("GET through proxy failed while wmu held (elapsed=%v): %v", elapsed, err)
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		t.Fatalf("read response body: %v", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d, want 200", resp.StatusCode)
	}
	if string(body) != "f407-proxy-ok:/reclaim-probe" {
		t.Fatalf("body=%q, want %q", string(body), "f407-proxy-ok:/reclaim-probe")
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("proxy response stalled while wmu held: elapsed=%v, want < 500ms", elapsed)
	}

	// Release the write lock and verify the queued exchange flushes to SQLite.
	locked = false
	tr.wmu.Unlock()

	flushDeadline := time.Now().Add(5 * time.Second)
	for tr.pendingRec.Load() > 0 && time.Now().Before(flushDeadline) {
		time.Sleep(5 * time.Millisecond)
	}
	rows, total, err := tr.Page(PageQuery{Path: "/reclaim-probe", RespMin: -1, RespMax: -1}, 0, 10)
	if err != nil {
		t.Fatalf("Page after unlock: %v", err)
	}
	if total != 1 || len(rows) != 1 {
		t.Fatalf("expected 1 flushed exchange for /reclaim-probe, got total=%d len=%d", total, len(rows))
	}

	// When reclaim is idle, a request followed immediately by Page() must be
	// deterministically visible via waitRecordsIdle without manual sleeps.
	resp2, err := client.Get(backend.URL + "/immediate-query")
	if err != nil {
		t.Fatalf("second GET through proxy failed: %v", err)
	}
	_, _ = io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("second status=%d, want 200", resp2.StatusCode)
	}
	rows2, total2, err := tr.Page(PageQuery{Path: "/immediate-query", RespMin: -1, RespMax: -1}, 0, 10)
	if err != nil {
		t.Fatalf("Page immediate-query: %v", err)
	}
	if total2 != 1 || len(rows2) != 1 {
		t.Fatalf("expected immediate Page visibility for /immediate-query, got total=%d len=%d", total2, len(rows2))
	}
}
