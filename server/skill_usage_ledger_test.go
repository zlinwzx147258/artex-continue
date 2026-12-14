package server

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/artex/db"
)

// The ledger name comes straight from the model, so it is often Chinese. Cutting
// it at a byte offset can split a character; postgres then rejects the invalid
// UTF-8 for a TEXT column and the row (a recorded "miss") is lost.
func TestLedgerSkillNameRuneSafe(t *testing.T) {
	// 128 runes of 3 bytes = 384 bytes: the old `name[:128]` cut landed mid-character.
	long := strings.Repeat("中文技能", 60)
	got := capLedgerSkillName(long)
	if !utf8.ValidString(got) {
		t.Fatalf("cap produced invalid UTF-8: %q", got)
	}
	if n := utf8.RuneCountInString(got); n != maxLedgerSkillName {
		t.Fatalf("capped to %d runes, want %d", n, maxLedgerSkillName)
	}
	if short := "SQL注入"; capLedgerSkillName(short) != short {
		t.Fatal("short name was altered")
	}
	if fixed := capLedgerSkillName(string([]byte{0xd6, 0xd0})); !utf8.ValidString(fixed) {
		t.Fatalf("invalid input not repaired: %q", fixed)
	}
}

// Metering must not be able to block a skill invocation: with the DB closed the
// INSERT fails immediately (rather than waiting on a dead pool) and the tool call
// still runs, while a cancelled caller context must not be the reason the row is
// skipped.
func TestSkillMeteringNeverBlocksInvocation(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		f169DBUnavailable(t, err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		f169DBUnavailable(t, err)
	}
	if err := pg.Close(); err != nil {
		t.Fatal(err)
	}
	m := &meteredSkill{pg: pg, agentKey: "worker"}
	start := time.Now()
	m.record(t.Context(), []byte(`{"name":"中文技能名","args":"{}"}`)) // must not panic or hang
	if elapsed := time.Since(start); elapsed > ledgerWriteTimeout {
		t.Fatalf("record took %v, over the %v ledger budget", elapsed, ledgerWriteTimeout)
	}
	// A ctx that is already cancelled still attempts the write (with its own
	// timeout) instead of silently dropping the row on a best-effort basis.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	m.record(cancelled, []byte(`{"name":"中文技能名"}`))
	// Malformed input stays a no-op.
	m.record(t.Context(), []byte("not json"))
	m.record(t.Context(), []byte(`{"name":"   "}`))
}
