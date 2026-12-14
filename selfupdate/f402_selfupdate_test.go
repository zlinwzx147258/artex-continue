package selfupdate

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type f402RoundTripFunc func(*http.Request) (*http.Response, error)

func (f f402RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestF402B50InstallStagedArtifactsHoldsSwapMuAtomically(t *testing.T) {
	dir := t.TempDir()
	p := Paths{
		Dir:     dir,
		Current: filepath.Join(dir, "artex"),
		New:     filepath.Join(dir, "artex.new"),
		Sum:     filepath.Join(dir, "artex.new.sha256"),
		Old:     filepath.Join(dir, "artex.old"),
		Marker:  filepath.Join(dir, "artex.upgrade.json"),
	}
	binPath := filepath.Join(dir, ".artex-extract-test.part")
	if err := os.WriteFile(binPath, []byte("new-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	sum, err := fileSHA256(binPath)
	if err != nil {
		t.Fatal(err)
	}

	// Hold swapMu (as Rollback() does) and prove installStagedArtifacts blocks
	// BEFORE writing p.Sum or renaming binPath -> p.New.
	swapMu.Lock()
	done := make(chan error, 1)
	go func() {
		done <- installStagedArtifacts(p, binPath, sum, "0.1.0", "v0.2.0", nil)
	}()

	time.Sleep(40 * time.Millisecond)
	if _, err := os.Stat(p.Sum); !os.IsNotExist(err) {
		swapMu.Unlock()
		t.Fatalf("p.Sum was written before swapMu was acquired: stat err=%v", err)
	}
	if _, err := os.Stat(p.New); !os.IsNotExist(err) {
		swapMu.Unlock()
		t.Fatalf("p.New was renamed before swapMu was acquired: stat err=%v", err)
	}
	if _, err := os.Stat(p.Marker); !os.IsNotExist(err) {
		swapMu.Unlock()
		t.Fatalf("p.Marker was written before swapMu was acquired: stat err=%v", err)
	}
	swapMu.Unlock()

	if err := <-done; err != nil {
		t.Fatalf("installStagedArtifacts failed: %v", err)
	}
	for _, f := range []string{p.Sum, p.New, p.Marker} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("expected %s to exist after installStagedArtifacts: %v", f, err)
		}
	}
}

func TestF402B50DownloadCapsOversizeBody(t *testing.T) {
	oldMax := maxDownloadBytes
	maxDownloadBytes = 1024
	t.Cleanup(func() { maxDownloadBytes = oldMax })

	// Server claims Size=0 (unknown/chunked) but streams 2048 bytes (> maxDownloadBytes).
	payload := bytes.Repeat([]byte("Z"), 2048)
	client := &http.Client{
		Transport: f402RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(payload)),
				Header:     make(http.Header),
			}, nil
		}),
	}
	dst := filepath.Join(t.TempDir(), "oversize.zip")
	asset := Asset{
		Name: "artex-test.zip",
		URL:  "https://objects.githubusercontent.com/artex-test.zip",
		Size: 0,
	}
	_, err := download(context.Background(), client, asset, dst, func(Phase, int, string) {})
	if err == nil || !strings.Contains(err.Error(), "大小上限") {
		t.Fatalf("expected oversize download error, got %v", err)
	}
	info, statErr := os.Stat(dst)
	if statErr != nil {
		t.Fatalf("stat dst: %v", statErr)
	}
	if info.Size() > maxDownloadBytes+1 {
		t.Fatalf("download wrote %d bytes past LimitReader bound %d", info.Size(), maxDownloadBytes+1)
	}

	// Declared asset.Size > maxDownloadBytes must be rejected before fetching.
	called := false
	clientNoFetch := &http.Client{
		Transport: f402RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			called = true
			return nil, io.EOF
		}),
	}
	assetHuge := Asset{
		Name: "huge.zip",
		URL:  "https://objects.githubusercontent.com/huge.zip",
		Size: maxDownloadBytes + 100,
	}
	if _, err := download(context.Background(), clientNoFetch, assetHuge, dst, func(Phase, int, string) {}); err == nil {
		t.Fatal("expected error for declared oversize asset")
	}
	if called {
		t.Fatal("download should reject declared oversize asset before sending HTTP request")
	}
}
