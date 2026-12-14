package traffic

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/safedial"
	mproxy "github.com/lqqyt2423/go-mitmproxy/proxy"
)

func f402FreeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestF402B47CloseShutsDownProxyAndRecordSkipsWhenStopping(t *testing.T) {
	addr := f402FreeLoopbackAddr(t)
	tr, err := Open(t.TempDir(), addr)
	if err != nil {
		t.Fatal(err)
	}

	startErr := make(chan error, 1)
	go func() {
		startErr <- tr.Start()
	}()

	// Wait until the proxy listener is accepting TCP connections.
	deadline := time.Now().Add(3 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("proxy did not start listening on %s: %v", addr, err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	if err := tr.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	select {
	case err := <-startErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("unexpected Start error after Close: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Start() did not return after Traffic.Close()")
	}

	// Port must be released and re-bindable after Close().
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("proxy port %s still bound after Close(): %v", addr, err)
	}
	_ = ln.Close()

	// record() after Close() must return early without panicking or writing to closed DB.
	u, _ := url.Parse("http://after-close.example/test")
	tr.record(&mproxy.Flow{
		Request:  &mproxy.Request{Method: http.MethodGet, URL: u, Proto: "HTTP/1.1", Header: http.Header{}},
		Response: &mproxy.Response{StatusCode: 200, Header: http.Header{}, Body: []byte("ok")},
	})
}

func TestF402B47SafedialPostureEnforcedOnProxy(t *testing.T) {
	// Ensure clean posture env for the default ModeSensitive checks.
	t.Setenv(safedial.AllowSensitiveEnv, "")
	t.Setenv(safedial.StrictEnv, "")

	tr, err := Open(t.TempDir(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()

	// Blocked in default ModeSensitive: cloud metadata, unspecified, link-local IPv6, multicast.
	for _, target := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://0.0.0.0:8080/",
		"http://[fe80::1]/",
		"http://224.0.0.1/",
	} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		if err := tr.checkUpstreamTarget(req); err == nil {
			t.Fatalf("expected ModeSensitive to refuse %s", target)
		}
	}

	// Allowed in default ModeSensitive: RFC1918 & loopback lab targets.
	for _, target := range []string{
		"http://127.0.0.1:8080/",
		"http://10.10.0.5:8000/",
		"http://192.168.1.10/",
	} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		if err := tr.checkUpstreamTarget(req); err != nil {
			t.Fatalf("expected ModeSensitive to allow lab target %s, got %v", target, err)
		}
	}

	// Strict mode additionally blocks loopback literal and localhost DNS resolution.
	t.Setenv(safedial.StrictEnv, "1")
	for _, target := range []string{
		"http://127.0.0.1:8080/",
		"http://[::1]:8080/",
		"http://localhost:8080/",
	} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		if err := tr.checkUpstreamTarget(req); err == nil {
			t.Fatalf("expected ModeStrict to refuse %s", target)
		}
	}

	// End-to-end live proxy check: a loopback target works in default ModeSensitive,
	// and is rejected with 502 (never hitting the backend) under ModeStrict.
	var hits int
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("lab-ok"))
	}))
	defer backend.Close()

	addr := f402FreeLoopbackAddr(t)
	live, err := Open(t.TempDir(), addr)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = live.Start() }()
	defer live.Close()

	deadline := time.Now().Add(3 * time.Second)
	for {
		if c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond); err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("live proxy did not start on %s", addr)
		}
		time.Sleep(20 * time.Millisecond)
	}

	proxyURL, _ := url.Parse("http://" + addr)
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
		Timeout:   5 * time.Second,
	}

	t.Setenv(safedial.StrictEnv, "")
	resp, err := client.Get(backend.URL + "/ok")
	if err != nil {
		t.Fatalf("expected loopback request via proxy to succeed in ModeSensitive: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || hits != 1 {
		t.Fatalf("expected 200 and 1 hit in ModeSensitive, got status=%d hits=%d", resp.StatusCode, hits)
	}

	t.Setenv(safedial.StrictEnv, "1")
	resp2, err := client.Get(backend.URL + "/blocked")
	if err != nil {
		t.Fatalf("unexpected transport error on strict block: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 when safedial blocks target, got %d", resp2.StatusCode)
	}
	if hits != 1 {
		t.Fatalf("blocked target was still dialed! hits=%d want 1", hits)
	}
}

func TestF402B48SpillAtomicAndFallsBackOnStatError(t *testing.T) {
	tr, err := Open(t.TempDir(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()

	body := bytes.Repeat([]byte("A"), maxInlineBody+1024)
	sum := sha256.Sum256(body)
	h := hex.EncodeToString(sum[:])

	// Normal spill writes atomically and sets hash.
	sb := tr.spill(body, "text/plain")
	if sb.hash != h {
		t.Fatalf("expected hash %s, got %q", h, sb.hash)
	}
	blobPath := filepath.Join(tr.dir, "_blobs", "sha256", h[:2], h+".bin")
	got, err := os.ReadFile(blobPath)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("spilled blob mismatch err=%v len=%d", err, len(got))
	}

	// Replace blobPath with a directory so spill cannot treat it as a valid blob;
	// must fall back to inline preview with empty hash (no dangling hash).
	if err := os.Remove(blobPath); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(blobPath, 0o755); err != nil {
		t.Fatal(err)
	}
	sb2 := tr.spill(body, "text/plain")
	if sb2.hash != "" {
		t.Fatalf("expected empty hash fallback when blob path is a directory, got %q", sb2.hash)
	}
	if len(sb2.inline) == 0 {
		t.Fatal("expected inline preview on fallback")
	}

	// Cause non-IsNotExist os.Stat error by placing a regular file where a parent dir belongs.
	body2 := bytes.Repeat([]byte("B"), maxInlineBody+1024)
	sum2 := sha256.Sum256(body2)
	h2 := hex.EncodeToString(sum2[:])
	// Create a regular file at bucket path so MkdirAll fails (or create file inside dir).
	bucketDir := filepath.Join(tr.dir, "_blobs", "sha256", h2[:2])
	if err := os.MkdirAll(filepath.Dir(bucketDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bucketDir, []byte("not-a-dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	sb3 := tr.spill(body2, "text/plain")
	if sb3.hash != "" {
		t.Fatalf("expected empty hash fallback when bucket path fails, got %q", sb3.hash)
	}
}

func TestF402B49DeleteHostEscapesLikeWildcards(t *testing.T) {
	tr, err := Open(t.TempDir(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()

	insertArchiveRecoveryExchange(t, tr, "ex-1", "alpha.example.com")
	insertArchiveRecoveryExchange(t, tr, "ex-2", "beta_1.example.com")
	insertArchiveRecoveryExchange(t, tr, "ex-3", "gamma%2.example.com")

	// Passing "%" must ONLY match literal "%", NOT wipe all hosts.
	deleted, err := tr.DeleteHost("%")
	if err != nil {
		t.Fatalf("DeleteHost('%%') failed: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("DeleteHost('%%') deleted %d rows, want 1", deleted)
	}
	count, err := tr.Count()
	if err != nil || count != 2 {
		t.Fatalf("remaining count=%d err=%v, want 2", count, err)
	}

	// Passing "_" must ONLY match literal "_", NOT any single char.
	deleted, err = tr.DeleteHost("_")
	if err != nil {
		t.Fatalf("DeleteHost('_') failed: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("DeleteHost('_') deleted %d rows, want 1", deleted)
	}
	count, err = tr.Count()
	if err != nil || count != 1 {
		t.Fatalf("remaining count=%d err=%v, want 1", count, err)
	}
}

func TestF402B49RecoverNonArchiveDeleteStageUsesCommitSentinel(t *testing.T) {
	// Case 1: Uncommitted non-archive stage whose host has 0 SQLite rows (legacy dir only)
	// must be rolled back (NOT deleted) because delete_stage_commits has no sentinel row.
	dir1 := t.TempDir()
	tr1, err := Open(dir1, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tr1.Close()

	const host1 = "orphan-legacy.example"
	legacyDir1 := filepath.Join(dir1, sanitize(host1))
	if err := os.MkdirAll(legacyDir1, 0o755); err != nil {
		t.Fatal(err)
	}
	marker1 := filepath.Join(legacyDir1, "request.http")
	if err := os.WriteFile(marker1, []byte("uncommitted"), 0o600); err != nil {
		t.Fatal(err)
	}
	stage1, err := tr1.StageDeleteHostsExact([]string{host1})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate crash before tx.Commit(): SQLite rolls back delete_stage_commits row.
	simulateTrafficStageProcessExit(t, stage1)

	if err := tr1.RecoverHostDeleteStages(nil); err != nil {
		t.Fatalf("RecoverHostDeleteStages (uncommitted) failed: %v", err)
	}
	if _, err := os.Stat(marker1); err != nil {
		t.Fatalf("uncommitted legacy dir with 0 SQLite rows was wrongly deleted: %v", err)
	}

	// Case 2: Committed non-archive stage where new traffic arrived post-commit
	// before the background reapStage deleted stageDir must finish reaping stageDir
	// WITHOUT restoring the old legacy dir and WITHOUT deleting the new traffic!
	dir2 := t.TempDir()
	tr2, err := Open(dir2, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tr2.Close()

	const host2 = "committed-retraffic.example"
	insertArchiveRecoveryExchange(t, tr2, "old-ex", host2)
	legacyDir2 := filepath.Join(dir2, sanitize(host2))
	if err := os.MkdirAll(legacyDir2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir2, "old.http"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	stage2, err := tr2.StageDeleteHostsExact([]string{host2})
	if err != nil {
		t.Fatal(err)
	}
	// Commit SQLite tx directly (writing sentinel row) WITHOUT running reapStage,
	// simulating a crash right after tx.Commit() and before reapStage ran.
	if err := stage2.tx.Commit(); err != nil {
		t.Fatal(err)
	}
	stage2.done = true
	stage2.traffic.wmu.Unlock()

	// New traffic arrives for the same host after the delete committed!
	insertArchiveRecoveryExchange(t, tr2, "new-ex-after-commit", host2)

	if err := tr2.RecoverHostDeleteStages(nil); err != nil {
		t.Fatalf("RecoverHostDeleteStages (committed) failed: %v", err)
	}
	if _, err := os.Stat(legacyDir2); !os.IsNotExist(err) {
		t.Fatalf("committed legacy dir was wrongly resurrected: stat err=%v", err)
	}
	if _, err := os.Stat(stage2.stageDir); !os.IsNotExist(err) {
		t.Fatalf("committed stageDir was not reaped: stat err=%v", err)
	}
	// The post-commit exchange MUST survive recovery!
	var gotID string
	if err := tr2.DB().QueryRow(`SELECT id FROM exchanges WHERE host=?`, host2).Scan(&gotID); err != nil {
		t.Fatalf("post-commit exchange was wrongly deleted during recovery: %v", err)
	}
	if !strings.EqualFold(gotID, "new-ex-after-commit") {
		t.Fatalf("unexpected surviving exchange id=%q", gotID)
	}
}
