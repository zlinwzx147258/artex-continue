package db

import (
	"context"
	"time"
)

// LLM failover health: one row per profile tracking its circuit-breaker state.
// The authoritative copy lives in memory (llmpool.Registry); this table only
// survives a restart so a cooling-off window isn't silently reset by one.

// LLMHealth is one profile's circuit-breaker state.
type LLMHealth struct {
	ProfileID int64      `json:"profile_id"`
	Fails     int        `json:"fails"`      // consecutive failures; cleared on success
	Trips     int        `json:"trips"`      // total trips, drives the backoff ladder
	OpenUntil *time.Time `json:"open_until"` // nil/past = closed (healthy)
	LastError string     `json:"last_error"`
	LastAt    time.Time  `json:"last_at"`
}

// LoadLLMHealth returns the persisted breaker states worth restoring after a
// restart: profiles whose cooling-off window is still open, plus profiles that
// carry a Trips count.
//
// Rows whose window already expired come back healthy (Fails cleared, OpenUntil
// nil) so a profile that finished cooling while we were down is re-probed — but
// their Trips is preserved. Trips indexes the backoff ladder (coolFor), and the
// old "expired rows are skipped entirely" filter lost it: memory restarted at 0,
// the next failure used the shortest window again, and the following save then
// overwrote the row's historical count with the reset value.
func (d *DB) LoadLLMHealth() ([]LLMHealth, error) {
	now := time.Now()
	rows, err := d.Query(`SELECT profile_id,fails,trips,open_until,COALESCE(last_error,''),last_at
FROM llm_profile_health
WHERE (open_until IS NOT NULL AND open_until > now()) OR trips > 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LLMHealth
	for rows.Next() {
		var h LLMHealth
		if err := rows.Scan(&h.ProfileID, &h.Fails, &h.Trips, &h.OpenUntil, &h.LastError, &h.LastAt); err != nil {
			return nil, err
		}
		if h.OpenUntil == nil || !h.OpenUntil.After(now) {
			// Window finished while we were down: healthy again, but the ladder stays.
			h.Fails = 0
			h.OpenUntil = nil
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// SaveLLMHealth upserts one profile's circuit-breaker state. last_at is the
// caller's event time, not now(): the caller batches writes through a FIFO queue,
// so stamping the row with the write time would make an older event look newer
// than a later one and defeat the last_at ordering guard below.
//
// The guard rejects a write whose event predates what the row already holds. Two
// processes (or a retried flush) can otherwise apply the same profile's events out
// of order, and an older "tripped" write landing after a newer "recovered" one
// would resurrect an open breaker in the DB.
//
// Every TEXT column this statement writes is cleaned, not just last_error: F50
// added utf8Clean to last_error because that is where the observed failure came
// from, but the guard means the same INSERT can also carry a *previous* call's
// error text, and any future text column would silently reopen the hole. The
// remaining columns are int/bool/timestamptz, which cannot hold a bad byte
// sequence at all.
func (d *DB) SaveLLMHealth(h LLMHealth) error {
	return d.saveLLMHealthContext(context.Background(), h)
}

func (d *DB) saveLLMHealthContext(ctx context.Context, h LLMHealth) error {
	h.LastError = utf8Clean(h.LastError)
	_, err := d.ExecContext(ctx, `
INSERT INTO llm_profile_health(profile_id,fails,trips,open_until,last_error,last_at)
VALUES ($1,$2,$3,$4,$5,$6)
ON CONFLICT (profile_id) DO UPDATE SET
  fails=EXCLUDED.fails, trips=EXCLUDED.trips, open_until=EXCLUDED.open_until,
  last_error=EXCLUDED.last_error, last_at=EXCLUDED.last_at
WHERE llm_profile_health.last_at <= EXCLUDED.last_at`,
		h.ProfileID, h.Fails, h.Trips, h.OpenUntil, h.LastError, h.LastAt)
	return err
}

// ClearLLMHealth drops one profile's state (manual "recover now" from the UI).
func (d *DB) ClearLLMHealth(profileID int64) error {
	return d.clearLLMHealthContext(context.Background(), profileID)
}

func (d *DB) clearLLMHealthContext(ctx context.Context, profileID int64) error {
	_, err := d.ExecContext(ctx, `DELETE FROM llm_profile_health WHERE profile_id=$1`, profileID)
	return err
}
