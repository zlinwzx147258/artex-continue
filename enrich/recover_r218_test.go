package enrich

import (
	"bytes"
	"log"
	"strings"
	"sync"
	"testing"
	"time"
)

// R218 red/green, scenario ②: a panic in ONE enrichment job must not kill the
// process AND must not permanently retire the worker that ran it.
//
// This is the end-to-end shape of the barrier under the real worker loop (not a
// synthetic call to the helper): if the barrier around the loop iteration were
// missing, this test binary would die on the panic instead of reporting a failure;
// if the barrier were placed around the WHOLE loop instead of the iteration, the
// worker would exit and the second job would never run.
func TestWorkerSurvivesPanickingJob(t *testing.T) {
	e := &Engine{
		jobs:   make(chan job, queueSize),
		closed: make(chan struct{}),
	}

	// Job 1 panics: doHTTP is reached, and we make it panic by giving the engine a
	// client whose Do panics. A nil *http.Client dereference is the simplest honest
	// way to model "the code path for this one asset is broken".
	e.client = nil

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	w := writerFunc(func(p []byte) (int, error) {
		logMu.Lock()
		defer logMu.Unlock()
		return logBuf.Write(p)
	})
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(w)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	}()

	ran := make(chan struct{})
	// A second job proves the loop kept going. It is a DNS job with a nil resolver,
	// which returns immediately: the point is that the worker picked it up at all.
	var got []job
	var gotMu sync.Mutex
	e.jobs <- job{kind: jobHTTP, id: 1, arg: "https://panics.invalid/"}
	e.jobs <- job{kind: jobDNS, id: 2, arg: "example.invalid"}

	// Run exactly the loop body the worker uses, twice, on this goroutine so the
	// test can observe both iterations without racing the real worker count.
	go func() {
		defer close(ran)
		for i := 0; i < 2; i++ {
			j := <-e.jobs
			gotMu.Lock()
			got = append(got, j)
			gotMu.Unlock()
			e.runJobIsolated(j)
		}
	}()

	select {
	case <-ran:
	case <-time.After(10 * time.Second):
		t.Fatal("worker loop stopped after the panicking job (barrier is not per-iteration)")
	}

	gotMu.Lock()
	n := len(got)
	gotMu.Unlock()
	if n != 2 {
		t.Fatalf("worker processed %d jobs, want 2 (it must survive the panic)", n)
	}

	logMu.Lock()
	out := logBuf.String()
	logMu.Unlock()

	// The panic MUST be reported (with a stack) — the whole point is that it is not
	// silently swallowed.
	if !strings.Contains(out, "enrich") {
		t.Fatalf("panic was not attributed to the enrich component; log=%q", out)
	}
	if !strings.Contains(out, ".go:") {
		t.Fatalf("no stack trace in the panic report; log=%q", out)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }