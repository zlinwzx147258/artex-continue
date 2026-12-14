package db

// F26 regression guards. Each test names the OCR finding it pins.

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestIPKeyCanonicalizesForms pins OCR 41: IPKey only trimmed, so two spellings
// of one address produced different nkeys and UNIQUE(type, nkey) admitted the same
// host as several assets.
func TestIPKeyCanonicalizesForms(t *testing.T) {
	same := [][]string{
		{"2001:db8::1", "2001:0db8:0:0:0:0:0:1", "2001:DB8::1"},
		{"1.2.3.4", "::ffff:1.2.3.4"},
		{"  10.0.0.1  ", "10.0.0.1"},
	}
	for _, group := range same {
		want := IPKey(group[0])
		for _, variant := range group[1:] {
			if got := IPKey(variant); got != want {
				t.Errorf("IPKey(%q) = %q, want %q (same host as %q)", variant, got, want, group[0])
			}
		}
	}
	if got, want := IPKey("2001:db8::1"), "2001:db8::1"; got != want {
		t.Errorf("IPKey canonical form = %q, want %q", got, want)
	}
	// Non-IP input must stay a stable, case-folded key.
	if got, want := IPKey("  Example.COM "), "example.com"; got != want {
		t.Errorf("IPKey(non-IP) = %q, want %q", got, want)
	}
}

// TestAddDigestRejectsUnmarshalablePayload pins OCR 29: the discarded
// json.Marshal error turned an unmarshalable payload into an empty string, and the
// caller only saw an unrelated "invalid input syntax for type json" from the INSERT.
func TestAddDigestRejectsUnmarshalablePayload(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	expID, err := d.CreateExploration("f26 digest marshal", "f26 digest marshal")
	if err != nil {
		t.Fatalf("create exploration: %v", err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM exploration_edges WHERE exploration_id=$1`, expID)
		_, _ = d.Exec(`DELETE FROM exploration_nodes WHERE exploration_id=$1`, expID)
		_, _ = d.Exec(`DELETE FROM explorations WHERE id=$1`, expID)
	})
	store := d.Exploration(expID)

	// A channel is not JSON-serializable — exactly the class of value the report
	// says callers can put into payload.
	_, err = store.AddDigest(map[string]any{"bad": make(chan int)}, nil)
	if err == nil {
		t.Fatal("AddDigest accepted an unmarshalable payload")
	}
	// The error must name the real cause, not a downstream SQL syntax failure.
	if want := "marshal digest payload"; !strings.Contains(err.Error(), want) {
		t.Errorf("error %q does not mention %q", err.Error(), want)
	}
}

// seedLLMProfile inserts a real llm_profiles row: llm_profile_health.profile_id
// has an FK, so the breaker tests cannot use a bare synthetic id.
func seedLLMProfile(t *testing.T, d *DB, name string) int64 {
	t.Helper()
	var id int64
	if err := d.QueryRow(`INSERT INTO llm_profiles(name,format,model) VALUES($1,'openai','f26-model') RETURNING id`,
		name).Scan(&id); err != nil {
		t.Fatalf("seed llm profile: %v", err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM llm_profile_health WHERE profile_id=$1`, id)
		_, _ = d.Exec(`DELETE FROM llm_profiles WHERE id=$1`, id)
	})
	return id
}

// TestSaveLLMHealthKeepsLadderGuard pins OCR 39: last_at used to be stamped now(),
// so an older event flushed later looked newer than the newer one it overwrote.
func TestSaveLLMHealthKeepsLadderGuard(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	profileID := seedLLMProfile(t, d, "zz_f26_health_order")
	_ = d.ClearLLMHealth(profileID)

	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	openUntil := base.Add(30 * time.Minute)
	newer := LLMHealth{ProfileID: profileID, Fails: 0, Trips: 3, OpenUntil: &openUntil,
		LastError: "newer", LastAt: base.Add(time.Minute)}
	if err := d.SaveLLMHealth(newer); err != nil {
		t.Fatalf("save newer: %v", err)
	}

	// Out-of-order flush of an OLDER event: must not roll the row back.
	older := LLMHealth{ProfileID: profileID, Fails: 2, Trips: 1, LastError: "older", LastAt: base}
	if err := d.SaveLLMHealth(older); err != nil {
		t.Fatalf("save older: %v", err)
	}

	var trips int
	var lastError string
	if err := d.QueryRow(`SELECT trips, COALESCE(last_error,'') FROM llm_profile_health WHERE profile_id=$1`,
		profileID).Scan(&trips, &lastError); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if trips != 3 || lastError != "newer" {
		t.Errorf("stale write was applied: trips=%d last_error=%q, want 3/\"newer\"", trips, lastError)
	}
}

// TestLoadLLMHealthPreservesTrips pins OCR 38: expired rows were skipped entirely,
// so the cumulative Trips that drives the backoff ladder was lost on restart and
// the next save overwrote the stored count with the reset value.
func TestLoadLLMHealthPreservesTrips(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	expiredID := seedLLMProfile(t, d, "zz_f26_health_expired")
	openID := seedLLMProfile(t, d, "zz_f26_health_open")
	_ = d.ClearLLMHealth(expiredID)
	_ = d.ClearLLMHealth(openID)

	past := time.Now().UTC().Add(-time.Hour)
	future := time.Now().UTC().Add(time.Hour)
	if err := d.SaveLLMHealth(LLMHealth{ProfileID: expiredID, Fails: 2, Trips: 4,
		OpenUntil: &past, LastAt: past}); err != nil {
		t.Fatalf("seed expired: %v", err)
	}
	if err := d.SaveLLMHealth(LLMHealth{ProfileID: openID, Fails: 1, Trips: 2,
		OpenUntil: &future, LastAt: time.Now().UTC()}); err != nil {
		t.Fatalf("seed open: %v", err)
	}

	rows, err := d.LoadLLMHealth()
	if err != nil {
		t.Fatalf("LoadLLMHealth: %v", err)
	}
	byID := map[int64]LLMHealth{}
	for _, h := range rows {
		byID[h.ProfileID] = h
	}

	expired, ok := byID[expiredID]
	if !ok {
		t.Fatalf("expired profile %d was dropped, so its Trips ladder is lost", expiredID)
	}
	if expired.Trips != 4 {
		t.Errorf("expired Trips = %d, want 4 (the ladder must survive the restart)", expired.Trips)
	}
	if expired.Fails != 0 || expired.OpenUntil != nil {
		t.Errorf("expired row must come back healthy, got fails=%d open_until=%v", expired.Fails, expired.OpenUntil)
	}

	open, ok := byID[openID]
	if !ok {
		t.Fatalf("still-cooling profile %d was dropped", openID)
	}
	if open.Trips != 2 || open.Fails != 1 || open.OpenUntil == nil {
		t.Errorf("open row mangled: %+v", open)
	}
}

// TestDecideInterceptPendingIsAtomic pins OCR 34: the UPDATE had no
// status='pending' predicate and ignored RowsAffected, so a late timeout verdict
// overwrote an earlier final decision and a missing id reported success.
func TestDecideInterceptPendingIsAtomic(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	defer d.Close()

	id, err := d.CreateInterceptPending(0, 0, "zz_f26_pending", "worker", "Bash",
		[]byte(`{"command":"ls"}`), "f26 test", nil)
	if err != nil {
		t.Fatalf("seed pending: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_pending WHERE id=$1`, id) })

	if err := d.DecideInterceptPending(id, "allowed"); err != nil {
		t.Fatalf("first decision: %v", err)
	}
	// Second decision must not rewrite the settled state.
	if err := d.DecideInterceptPending(id, "timeout"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("second decision err = %v, want sql.ErrNoRows", err)
	}

	var status string
	if err := d.QueryRow(`SELECT status FROM intercept_pending WHERE id=$1`, id).Scan(&status); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if status != "allowed" {
		t.Errorf("final status = %q, want %q (the later verdict overwrote history)", status, "allowed")
	}

	// A missing id is not a silent success.
	if err := d.DecideInterceptPending(id+999999, "denied"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("missing id err = %v, want sql.ErrNoRows", err)
	}
}
