package selfupdate

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The upgrade marker is written immediately after a swap, right before the
// process exits — the highest-risk moment for a crash. A plain os.WriteFile
// truncated the target in place, so a crash mid-write left an empty/half-written
// file that readMarker then reported as corrupt, silently disabling the attempt
// counter and the auto-rollback. The write must be atomic: at every instant the
// marker path holds either the old content or the new one, never a partial file.
func TestWriteMarkerLeavesNoPartialFileOnFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "artex.upgrade.json")

	if err := writeMarker(path, marker{From: "0.3.7", To: "0.3.8", Attempts: 1}); err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if err := writeMarker(path, marker{From: "0.3.7", To: "0.3.9", Attempts: 2}); err != nil {
		t.Fatal(err)
	}
	got, found, err := readMarker(path)
	if err != nil || !found {
		t.Fatalf("readMarker: found=%v err=%v", found, err)
	}
	if got.To != "0.3.9" || got.Attempts != 2 {
		t.Fatalf("marker not updated: %+v", got)
	}
	if string(first) == "" {
		t.Fatal("first write produced an empty marker")
	}

	// No temp residue may be left behind next to the marker.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != filepath.Base(path) {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}
}

// cleanStaged must not leave a staged artifact that the next startup would retry.
// Its failures used to be dropped, contradicting the function's whole purpose.
func TestCleanStagedRemovesBothArtifacts(t *testing.T) {
	p := testPaths(t)
	writeText(t, p.New, "staged")
	writeText(t, p.Sum, "checksum")

	cleanStaged(p)

	for _, path := range []string{p.New, p.Sum} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s survived cleanStaged: %v", path, err)
		}
	}
	// Missing files are not an error condition.
	cleanStaged(p)
}

// A proxy written the common way ("host:port", no scheme) used to fail url.Parse
// and silently fall back to a DIRECT connection, bypassing the operator's proxy.
func TestNewClientAcceptsSchemelessProxy(t *testing.T) {
	c := NewClient("127.0.0.1:8080")
	defer CloseIdleConnections(c)
	tr, ok := c.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("unexpected transport %T", c.Transport)
	}
	if tr.Proxy == nil {
		t.Fatal("schemeless proxy was ignored: the client would connect directly")
	}
	req, err := http.NewRequest(http.MethodGet, "https://api.github.com/", nil)
	if err != nil {
		t.Fatal(err)
	}
	u, err := tr.Proxy(req)
	if err != nil || u == nil {
		t.Fatalf("proxy not applied: %v", err)
	}
	if u.Host != "127.0.0.1:8080" {
		t.Fatalf("proxy host = %q, want 127.0.0.1:8080", u.Host)
	}
}

// A whitelisted GET must reject a non-GitHub host on the FIRST request too, not
// only on redirects.
func TestGetRejectsNonGitHubHost(t *testing.T) {
	_, err := Get(t.Context(), NewClient(""), "https://evil.example.com/payload")
	if err == nil {
		t.Fatal("non-allowlisted host was accepted as the initial request")
	}
	if !strings.Contains(err.Error(), "拒绝") {
		t.Fatalf("unexpected error: %v", err)
	}
}
