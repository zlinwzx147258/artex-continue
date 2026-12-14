package enrich

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/safedial"
)

func TestF402B55ProbeBodyMetadataDropsLengthAndTitleWhenTruncated(t *testing.T) {
	// Complete read: length and title populated.
	fullBody := []byte("<html><title>Complete Page</title>hello</html>")
	gotLen, gotTitle := probeBodyMetadata(fullBody, false, nil, "https://example.test/")
	if gotLen == nil || *gotLen != int64(len(fullBody)) || gotTitle != "Complete Page" {
		t.Fatalf("complete body: len=%v title=%q", gotLen, gotTitle)
	}

	// Truncated read with readErr == nil (oversize > 1 MiB): MUST NOT publish
	// fake truncated ContentLength or partial PageTitle.
	truncBody := []byte("<html><title>Truncated Title</title>" + strings.Repeat("x", 64))
	gotLen, gotTitle = probeBodyMetadata(truncBody, true, nil, "https://example.test/big")
	if gotLen != nil || gotTitle != "" {
		t.Fatalf("truncated body must leave length=nil and title=\"\", got len=%v title=%q", gotLen, gotTitle)
	}
}

func TestF402B55CloseCancelsInFlightHTTPAndWaitsForWorkers(t *testing.T) {
	t.Setenv(safedial.AllowSensitiveEnv, "")
	t.Setenv(safedial.StrictEnv, "")

	reqStarted := make(chan struct{})
	reqCanceled := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(reqStarted)
		<-r.Context().Done()
		close(reqCanceled)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	e := &Engine{
		client: buildClient(nil),
		jobs:   make(chan job, queueSize),
		closed: make(chan struct{}),
		ctx:    ctx,
		cancel: cancel,
	}
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		e.worker()
	}()

	e.ProbeSite(42, srv.URL+"/slow")

	select {
	case <-reqStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not start HTTP probe")
	}

	start := time.Now()
	e.Close()
	elapsed := time.Since(start)

	if elapsed > 3*time.Second {
		t.Fatalf("Close() took %v waiting for in-flight HTTP request", elapsed)
	}
	select {
	case <-reqCanceled:
	case <-time.After(time.Second):
		t.Fatal("in-flight HTTP request was not canceled by Engine.Close()")
	}
}

func TestF402B55BuildClientUsesSafedialPosture(t *testing.T) {
	t.Setenv(safedial.AllowSensitiveEnv, "")
	t.Setenv(safedial.StrictEnv, "")

	// Default ModeSensitive blocks cloud metadata link-local address.
	c := buildClient(nil)
	req, err := http.NewRequest(http.MethodGet, "http://169.254.169.254/latest/meta-data/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "safedial") {
		t.Fatalf("expected safedial refusal for metadata IP, got err=%v", err)
	}

	// ModeStrict additionally blocks loopback targets.
	t.Setenv(safedial.StrictEnv, "1")
	cStrict := buildClient(nil)
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	resp2, err2 := cStrict.Get(srv.URL)
	if resp2 != nil {
		resp2.Body.Close()
	}
	if err2 == nil || !strings.Contains(err2.Error(), "safedial") {
		t.Fatalf("expected safedial strict refusal for loopback, got err=%v", err2)
	}
	if hits != 0 {
		t.Fatalf("loopback target was dialed under strict mode: hits=%d", hits)
	}
}
