package server

import (
	"sync"
	"testing"
	"time"
)

// TestHealthWriteQueueKeepsSubmissionOrder is the regression guard for the health
// persistence bug: independent per-change goroutines could reach PostgreSQL out of
// order, so the ClearLLMHealth issued when a profile recovered could be applied
// before the SaveLLMHealth that opened its breaker — leaving the DB asserting a
// cooling-off window the process had already ended. The single writer must apply
// every write in submission order.
func TestLLMPoolHealthWriteQueueKeepsSubmissionOrder(t *testing.T) {
	q := newHealthWriteQueue()

	const writes = 400
	var mu sync.Mutex
	var applied []int
	done := make(chan struct{}, writes)
	for i := 0; i < writes; i++ {
		seq := i
		q.enqueue(func() {
			mu.Lock()
			applied = append(applied, seq)
			mu.Unlock()
			done <- struct{}{}
		})
	}
	for i := 0; i < writes; i++ {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("queue stalled after %d writes", i)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(applied) != writes {
		t.Fatalf("applied=%d, want %d", len(applied), writes)
	}
	for i, got := range applied {
		if got != i {
			t.Fatalf("write %d applied at position %d — order broken: %v", got, i, applied[:i+1])
		}
	}
}

// TestHealthWriteQueueSurvivesFullBurst pushes more writes than the buffered
// wake-up can hold, which is where a naive "drop the notification" enqueue would
// silently lose work.
func TestLLMPoolHealthWriteQueueSurvivesFullBurst(t *testing.T) {
	q := newHealthWriteQueue()
	const writes = 5000
	var count int64
	var mu sync.Mutex
	done := make(chan struct{}, writes)
	for i := 0; i < writes; i++ {
		q.enqueue(func() {
			mu.Lock()
			count++
			mu.Unlock()
			done <- struct{}{}
		})
	}
	for i := 0; i < writes; i++ {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("only %d/%d writes applied", i, writes)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if count != writes {
		t.Fatalf("count=%d, want %d", count, writes)
	}
}

// TestHealthWriteQueueConcurrentProducers checks the enqueue path under contention:
// every write submitted must be applied exactly once, and the relative order of one
// producer's own writes must be preserved.
func TestLLMPoolHealthWriteQueueConcurrentProducers(t *testing.T) {
	q := newHealthWriteQueue()
	const producers, each = 8, 250
	var wg sync.WaitGroup
	var mu sync.Mutex
	perProducer := make([][]int, producers)
	applied := make(chan struct{}, producers*each)
	for p := 0; p < producers; p++ {
		wg.Add(1)
		go func(p int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				seq := i
				q.enqueue(func() {
					mu.Lock()
					perProducer[p] = append(perProducer[p], seq)
					mu.Unlock()
					applied <- struct{}{}
				})
				// A producer's enqueues must be visible to the writer in order even
				// when another producer interleaves: append happens under the mutex.
			}
		}(p)
	}
	for i := 0; i < producers*each; i++ {
		select {
		case <-applied:
		case <-time.After(10 * time.Second):
			t.Fatalf("only %d/%d writes applied", i, producers*each)
		}
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	for p, seqs := range perProducer {
		if len(seqs) != each {
			t.Fatalf("producer %d applied %d, want %d", p, len(seqs), each)
		}
		for i, got := range seqs {
			if got != i {
				t.Fatalf("producer %d order broken at %d: got %d (%v)", p, i, got, seqs[:i+1])
			}
		}
	}
}

// TestHealthWriteQueueAppliesLatestStateLast models the actual defect: a Trip
// (Save with an open breaker) followed by a Pass/Reset (Clear) must leave the DB
// cleared, never asserting the open breaker afterwards.
func TestLLMPoolHealthWriteQueueAppliesLatestStateLast(t *testing.T) {
	q := newHealthWriteQueue()
	var mu sync.Mutex
	var dbRow string // "" = no row (cleared), "open" = breaker row present
	settled := make(chan struct{})

	q.enqueue(func() {
		mu.Lock()
		dbRow = "open"
		mu.Unlock()
	})
	for i := 0; i < 200; i++ {
		q.enqueue(func() {}) // unrelated traffic in between
	}
	q.enqueue(func() {
		mu.Lock()
		dbRow = ""
		mu.Unlock()
		close(settled)
	})

	select {
	case <-settled:
	case <-time.After(5 * time.Second):
		t.Fatal("queue did not settle")
	}
	mu.Lock()
	defer mu.Unlock()
	if dbRow != "" {
		t.Fatalf("dbRow=%q: the Clear did not land after the Save (stale open breaker persisted)", dbRow)
	}
}
