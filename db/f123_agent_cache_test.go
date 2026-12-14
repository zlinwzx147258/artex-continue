package db

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// F123 — "write then immediately read it back" for every path that writes the
// `agents` table, plus the cache-behaviour assertions.
//
// This is the test F120 asked for. The reason it has to exist is that a read
// cache turns any missed invalidation into a *silent* stale read, which no
// existing test would notice. Each subtest below therefore writes through one
// specific path and asserts GetAgentByKey reflects it on the very next call —
// with no sleep, no retry and no TTL wait. If someone adds a write path and
// forgets to invalidate, that path's subtest fails immediately.
//
// The same file also covers the two writers that cannot be reached from package
// db at all:
//   - the raw INSERT in server/finding_retests.go (covered in the server package)
//   - the ON DELETE SET NULL cascade from llm_profiles, which has no statement
//     mentioning `agents` anywhere in the repo.

var (
	f123Once sync.Once
	f123DB   *DB
	f123Err  error
)

// f123SharedDB opens ONE handle for the whole F123 suite. Open() applies the
// schema under a global advisory lock (schemaMigrationLockKey); several agents
// run `go test` against this instance concurrently, and that lock is dominated
// by cross-process contention, so opening per test makes the suite take minutes
// in lock queue rather than the milliseconds its queries need. The handle is
// deliberately not closed per test — a shared handle cannot be, and the pool
// dies with the test process.
func f123SharedDB(t *testing.T) *DB {
	t.Helper()
	f123Once.Do(func() {
		dsn, _, err := DSN()
		if err != nil {
			f123Err = err
			return
		}
		f123DB, f123Err = Open(dsn)
	})
	if f123Err != nil {
		f178DBUnavailable(t, f123Err)
	}
	return f123DB
}

func openF123DB(t *testing.T) *DB {
	t.Helper()
	return f123SharedDB(t)
}

// f123CustomAgent creates a throwaway custom agent and registers its removal.
// Uniqueness is per-run so a leftover row from an interrupted run cannot make
// CreateAgent fail.
func f123CustomAgent(t *testing.T, d *DB, tag string) *Agent {
	t.Helper()
	key := fmt.Sprintf("f123_%s_%d", tag, time.Now().UnixNano())
	a, err := d.CreateAgent(key, "F123 "+tag, "cache test")
	if err != nil {
		t.Fatalf("CreateAgent(%s): %v", key, err)
	}
	t.Cleanup(func() { _ = d.DeleteAgent(key) })
	return a
}

// primeAndRead reads an agent once to populate the cache, then asserts the next
// read is served from the cache (otherwise the "write then read" assertions
// below would pass trivially by never having cached anything).
func primeAndRead(t *testing.T, d *DB, key string) *Agent {
	t.Helper()
	if _, err := d.GetAgentByKey(key); err != nil {
		t.Fatalf("prime read %s: %v", key, err)
	}
	before := cacheHitCount(t, d)
	a, err := d.GetAgentByKey(key)
	if err != nil {
		t.Fatalf("cached read %s: %v", key, err)
	}
	if cacheHitCount(t, d) == before {
		t.Fatalf("F123: second read of %q was not a cache hit — the cache is not active, so the write-then-read assertions below prove nothing", key)
	}
	return a
}

func cacheHitCount(t *testing.T, d *DB) int64 {
	t.Helper()
	_, hits, _ := d.AgentCacheStats()
	return hits
}

func TestF123ReadIsCached(t *testing.T) {
	d := openF123DB(t)
	a := f123CustomAgent(t, d, "cached")

	// Warm, then confirm a burst of reads costs at most one table access.
	if _, err := d.GetAgentByKey(a.Key); err != nil {
		t.Fatal(err)
	}
	resetAgentsTableScans(t, d)
	before := agentsTableScans(t, d)
	const calls = 200
	for i := 0; i < calls; i++ {
		got, err := d.GetAgentByKey(a.Key)
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		if got == nil || got.Key != a.Key {
			t.Fatalf("call %d: got %+v, want key %s", i, got, a.Key)
		}
	}
	delta := agentsTableScans(t, d) - before
	if delta > 1 {
		t.Fatalf("F123: %d cached reads cost %d table scans, want <=1 (R66: one scan per call)", calls, delta)
	}
	t.Logf("F123: %d reads of %s -> %d table scans", calls, a.Key, delta)
}

// TestF123WriteThenReadImmediateAllPaths walks every write path in package db.
// Each step writes and then reads *without any delay*: the cached value must
// never win over a value the caller just committed.
//
// One shared handle for every subtest: Open() re-applies the schema, and the
// package's TestMain reclaimer costs ~10s per connect, which would otherwise
// dominate the runtime on this host.
func TestF123WriteThenReadImmediateAllPaths(t *testing.T) {
	d := openF123DB(t)

	t.Run("CreateAgent", func(t *testing.T) {
		key := fmt.Sprintf("f123_create_%d", time.Now().UnixNano())
		// A read for the absent key caches a NEGATIVE entry; the create below must
		// clear it, otherwise the brand-new agent is invisible until the TTL.
		if a, err := d.GetAgentByKey(key); err != nil || a != nil {
			t.Fatalf("pre-create read: agent=%+v err=%v, want (nil,nil)", a, err)
		}
		created, err := d.CreateAgent(key, "created", "d")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.DeleteAgent(key) })
		got, err := d.GetAgentByKey(key)
		if err != nil || got == nil || got.ID != created.ID || got.Name != "created" {
			t.Fatalf("read right after CreateAgent = %+v err=%v, want id=%d name=created", got, err, created.ID)
		}
	})

	t.Run("UpdateAgentMeta", func(t *testing.T) {
		a := f123CustomAgent(t, d, "meta")
		primeAndRead(t, d, a.Key)
		if err := d.UpdateAgentMeta(a.Key, "renamed", "new desc"); err != nil {
			t.Fatal(err)
		}
		got, err := d.GetAgentByKey(a.Key)
		if err != nil || got == nil || got.Name != "renamed" || got.Description != "new desc" {
			t.Fatalf("read right after UpdateAgentMeta = %+v err=%v, want name=renamed desc=new desc", got, err)
		}
	})

	t.Run("DeleteAgent", func(t *testing.T) {
		a := f123CustomAgent(t, d, "delete")
		primeAndRead(t, d, a.Key)
		if err := d.DeleteAgent(a.Key); err != nil {
			t.Fatal(err)
		}
		got, err := d.GetAgentByKey(a.Key)
		if err != nil || got != nil {
			t.Fatalf("read right after DeleteAgent = %+v err=%v, want (nil,nil)", got, err)
		}
	})

	t.Run("SetAgentMaxTurns", func(t *testing.T) {
		a := f123CustomAgent(t, d, "maxturns")
		primeAndRead(t, d, a.Key)
		if err := d.SetAgentMaxTurns(a.Key, 77); err != nil {
			t.Fatal(err)
		}
		if got, _ := d.GetAgentByKey(a.Key); got == nil || got.MaxTurns != 77 {
			t.Fatalf("read right after SetAgentMaxTurns = %+v, want MaxTurns=77", got)
		}
	})

	t.Run("SetAgentRunSeconds", func(t *testing.T) {
		a := f123CustomAgent(t, d, "runsecs")
		primeAndRead(t, d, a.Key)
		if err := d.SetAgentRunSeconds(a.Key, 123); err != nil {
			t.Fatal(err)
		}
		if got, _ := d.GetAgentByKey(a.Key); got == nil || got.RunSecs != 123 {
			t.Fatalf("read right after SetAgentRunSeconds = %+v, want RunSecs=123", got)
		}
	})

	t.Run("SetAgentWebSearch", func(t *testing.T) {
		a := f123CustomAgent(t, d, "websearch")
		primeAndRead(t, d, a.Key)
		if err := d.SetAgentWebSearch(a.Key, true); err != nil {
			t.Fatal(err)
		}
		if got, _ := d.GetAgentByKey(a.Key); got == nil || !got.WebSearch {
			t.Fatalf("read right after SetAgentWebSearch = %+v, want WebSearch=true", got)
		}
	})

	t.Run("SetAgentInteractiveShell", func(t *testing.T) {
		a := f123CustomAgent(t, d, "shell")
		primeAndRead(t, d, a.Key)
		if err := d.SetAgentInteractiveShell(a.Key, true); err != nil {
			t.Fatal(err)
		}
		if got, _ := d.GetAgentByKey(a.Key); got == nil || !got.InteractiveShell {
			t.Fatalf("read right after SetAgentInteractiveShell = %+v, want InteractiveShell=true", got)
		}
	})

	t.Run("SetAgentWrapupPrompt", func(t *testing.T) {
		a := f123CustomAgent(t, d, "wrapup")
		primeAndRead(t, d, a.Key)
		if err := d.SetAgentWrapupPrompt(a.Key, "wrap it up"); err != nil {
			t.Fatal(err)
		}
		if got, _ := d.GetAgentByKey(a.Key); got == nil || got.WrapupPrompt != "wrap it up" {
			t.Fatalf("read right after SetAgentWrapupPrompt = %+v, want WrapupPrompt set", got)
		}
	})

	t.Run("SetAgentWrapupMaxTurns", func(t *testing.T) {
		a := f123CustomAgent(t, d, "wrapupturns")
		primeAndRead(t, d, a.Key)
		if err := d.SetAgentWrapupMaxTurns(a.Key, 9); err != nil {
			t.Fatal(err)
		}
		if got, _ := d.GetAgentByKey(a.Key); got == nil || got.WrapupMaxTurns != 9 {
			t.Fatalf("read right after SetAgentWrapupMaxTurns = %+v, want WrapupMaxTurns=9", got)
		}
	})

	t.Run("SetAgentTaskTimeoutWrapup", func(t *testing.T) {
		a := f123CustomAgent(t, d, "ttimeout")
		primeAndRead(t, d, a.Key)
		if err := d.SetAgentTaskTimeoutWrapup(a.Key, "task over", 11); err != nil {
			t.Fatal(err)
		}
		got, _ := d.GetAgentByKey(a.Key)
		if got == nil || got.TaskTimeoutWrapupPrompt != "task over" || got.TaskTimeoutWrapupMaxTurns != 11 {
			t.Fatalf("read right after SetAgentTaskTimeoutWrapup = %+v, want prompt+turns=11", got)
		}
	})

	t.Run("SetAgentTriggerBehavior", func(t *testing.T) {
		a := f123CustomAgent(t, d, "trigger")
		primeAndRead(t, d, a.Key)
		if err := d.SetAgentTriggerBehavior(a.Key, "parallel", "none", 3); err != nil {
			t.Fatal(err)
		}
		got, _ := d.GetAgentByKey(a.Key)
		if got == nil || got.TriggerRunMode != "parallel" || got.TriggerMergeMode != "none" || got.TriggerMaxParallel != 3 {
			t.Fatalf("read right after SetAgentTriggerBehavior = %+v, want parallel/none/3", got)
		}
	})

	t.Run("SetAgentLLMProfile", func(t *testing.T) {
		a := f123CustomAgent(t, d, "llmprofile")
		prof, err := d.SaveProfile(&LLMProfile{Name: fmt.Sprintf("f123-prof-%d", time.Now().UnixNano()), Format: "openai", Model: "m", APIKey: "k"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.DeleteProfile(prof) })

		primeAndRead(t, d, a.Key)
		if err := d.SetAgentLLMProfile(a.Key, &prof); err != nil {
			t.Fatal(err)
		}
		got, _ := d.GetAgentByKey(a.Key)
		if got == nil || got.LLMProfileID == nil || *got.LLMProfileID != prof {
			t.Fatalf("read right after SetAgentLLMProfile(bind) = %+v, want LLMProfileID=%d", got, prof)
		}
		// Unbind too: the nil direction has to invalidate just as hard.
		if err := d.SetAgentLLMProfile(a.Key, nil); err != nil {
			t.Fatal(err)
		}
		got, _ = d.GetAgentByKey(a.Key)
		if got == nil || got.LLMProfileID != nil {
			t.Fatalf("read right after SetAgentLLMProfile(unbind) = %+v, want LLMProfileID=nil", got)
		}
	})

	// The implicit writer: deleting an llm_profiles row cascades ON DELETE SET
	// NULL into agents.llm_profile_id. Nothing in this DELETE mentions `agents`,
	// so this is the one write path that an SQL-text-based invalidation sweep
	// would miss entirely.
	t.Run("DeleteProfileCascade", func(t *testing.T) {
		a := f123CustomAgent(t, d, "cascade")
		prof, err := d.SaveProfile(&LLMProfile{Name: fmt.Sprintf("f123-casc-%d", time.Now().UnixNano()), Format: "openai", Model: "m", APIKey: "k"})
		if err != nil {
			t.Fatal(err)
		}
		if err := d.SetAgentLLMProfile(a.Key, &prof); err != nil {
			t.Fatal(err)
		}
		primeAndRead(t, d, a.Key) // cache the row WITH the binding
		if err := d.DeleteProfile(prof); err != nil {
			t.Fatal(err)
		}
		got, err := d.GetAgentByKey(a.Key)
		if err != nil || got == nil || got.LLMProfileID != nil {
			t.Fatalf("read right after DeleteProfile = %+v err=%v, want LLMProfileID=nil (FK SET NULL cascade went unnoticed by the cache)", got, err)
		}
	})
}

// TestF123TTLHealsUnwiredWriter covers the writer class that cannot be
// enumerated from the SQL text: a change made behind the cache's back. The TTL
// is the backstop, so a stale answer is expected briefly and must be gone
// afterwards. UpdateAgentMeta is deliberately NOT used here — it invalidates;
// this does the UPDATE with raw SQL so nothing drops the cache.
func TestF123TTLHealsUnwiredWriter(t *testing.T) {
	d := openF123DB(t)
	a := f123CustomAgent(t, d, "ttl")
	primeAndRead(t, d, a.Key)

	if _, err := d.Exec(`UPDATE agents SET name='unwired-writer' WHERE key=$1`, a.Key); err != nil {
		t.Fatal(err)
	}
	// Immediately after an unwired write the cache is allowed to be stale.
	if got, _ := d.GetAgentByKey(a.Key); got == nil || got.Name == "unwired-writer" {
		t.Fatalf("expected the cached value to still be in effect right after an unwired write, got %+v", got)
	}

	// Past the TTL (plus the async-refresh margin) the table must win again.
	deadline := time.Now().Add(agentCacheTTL + 4*time.Second)
	var last *Agent
	for time.Now().Before(deadline) {
		time.Sleep(250 * time.Millisecond)
		got, err := d.GetAgentByKey(a.Key)
		if err != nil {
			t.Fatal(err)
		}
		last = got
		if got != nil && got.Name == "unwired-writer" {
			t.Logf("F123: TTL healed the unwired write after ~%v", time.Since(deadline.Add(-(agentCacheTTL + 4*time.Second))))
			return
		}
	}
	t.Fatalf("F123: unwired write never became visible within %v (last=%+v) — the TTL backstop is not working", agentCacheTTL+4*time.Second, last)
}

// TestF123ConcurrentReadersSeeCommittedWrites is the consistency assertion that
// stands in for `-race` on this host (CGO is disabled, so the race detector is
// unavailable). Writers flip a flag through the invalidating path while readers
// hammer GetAgentByKey; every observed value must decode to one of the two
// committed states. A torn read, a value from a third state, or a nil would
// mean the cache published something that was never committed.
func TestF123ConcurrentReadersSeeCommittedWrites(t *testing.T) {
	d := openF123DB(t)
	a := f123CustomAgent(t, d, "race")

	const rounds = 60
	// Prime the observable value BEFORE the readers start, so from here on the
	// only states a correct read can return are "even" and "odd". Without this
	// the readers legitimately observe the name CreateAgent committed.
	if err := d.UpdateAgentMeta(a.Key, "even", ""); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var bad int64
	var mu sync.Mutex
	record := func(msg string) {
		mu.Lock()
		bad++
		if bad <= 5 {
			t.Errorf("%s", msg)
		}
		mu.Unlock()
	}

	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				got, err := d.GetAgentByKey(a.Key)
				if err != nil {
					record(fmt.Sprintf("concurrent read error: %v", err))
					return
				}
				if got == nil {
					record("concurrent read returned nil for an existing agent")
					return
				}
				if got.Key != a.Key || (got.Name != "even" && got.Name != "odd") {
					record(fmt.Sprintf("read a value that was never committed: %+v", got))
					return
				}
			}
		}()
	}

	for i := 0; i < rounds; i++ {
		name := "even"
		if i%2 == 1 {
			name = "odd"
		}
		if err := d.UpdateAgentMeta(a.Key, name, ""); err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()

	// And the last committed write must be what a fresh read reports.
	got, err := d.GetAgentByKey(a.Key)
	if err != nil || got == nil || got.Name != "odd" {
		t.Fatalf("final read = %+v err=%v, want name=odd (the last write)", got, err)
	}
}
