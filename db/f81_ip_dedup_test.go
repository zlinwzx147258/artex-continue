package db

// F81 regression guard: OCR 41 canonicalized IP literals only inside IPKey
// (db/nkey.go), which the write path never calls. assets has no nkey column —
// uq_av2_ip is a unique index over the plain text column assets.ip — so the
// ON CONFLICT in UpsertIP keyed on whatever spelling the caller passed and two
// spellings of one host landed as two rows. This test exercises the real write
// path, not the helper, because that gap is exactly what shipped.

import (
	"testing"
)

// f81IPLiterals lists every spelling this test can persist, raw and canonical,
// so the defer in TestUpsertIPDedupesSpellings can clean up unconditionally.
var f81IPLiterals = []string{
	"2001:db8::1", "2001:0db8:0:0:0:0:0:1", "2001:DB8::1",
	"2001:db8:2::1", "2001:DB8:2::1",
	"1.2.3.4", "::ffff:1.2.3.4",
}

// f81IPPairs groups the spellings that must collapse onto one row. Each pair
// sits on its own network, so the row count below can be taken by c_segment and
// cannot mistake an unrelated leftover row for this pair's duplicate.
var f81IPPairs = [][2]string{
	{"2001:db8::1", "2001:0db8:0:0:0:0:0:1"}, // zero-compression
	{"2001:db8:2::1", "2001:DB8:2::1"},       // hex case
	{"1.2.3.4", "::ffff:1.2.3.4"},            // IPv4-mapped IPv6
}

// TestUpsertIPDedupesSpellings pins the fix: the accepted spellings of one
// address must collapse onto a single asset row instead of one row per spelling.
func TestUpsertIPDedupesSpellings(t *testing.T) {
	d, av2, _ := testSetup(t)
	defer d.Close()
	// Every spelling this test can leave behind, raw and canonical. Registered
	// with defer (not t.Cleanup) on purpose: t.Cleanup callbacks run after
	// `defer d.Close()`, so their DELETEs would hit a closed pool and vanish
	// silently — which is how the first version of this test leaked rows.
	defer func() {
		for _, lit := range f81IPLiterals {
			d.Exec(`DELETE FROM assets WHERE type='ip' AND ip = $1`, lit)
		}
	}()

	for _, pair := range f81IPPairs {
		id1, err := av2.UpsertIP(UpsertIPReq{IP: pair[0]})
		if err != nil {
			t.Fatalf("UpsertIP(%q): %v", pair[0], err)
		}
		// Before the fix this call failed outright for the IPv4-mapped form:
		// calcCSegment built "::ffff:1.2.3.0/24", which PostgreSQL rejects as cidr.
		id2, err := av2.UpsertIP(UpsertIPReq{IP: pair[1]})
		if err != nil {
			t.Fatalf("UpsertIP(%q): %v (same host as %q)", pair[1], err, pair[0])
		}
		if id1 != id2 {
			t.Errorf("one host, two asset rows: UpsertIP(%q)=%d, UpsertIP(%q)=%d",
				pair[0], id1, pair[1], id2)
		}
		var rows int
		if err := d.QueryRow(
			`SELECT count(*) FROM assets WHERE type='ip' AND c_segment = $1::cidr`,
			calcCSegment(pair[0])).Scan(&rows); err != nil {
			t.Fatalf("count rows for %q: %v", pair[0], err)
		}
		if rows != 1 {
			t.Errorf("%q and %q produced %d ip assets, want 1", pair[0], pair[1], rows)
		}
	}
}

// TestCanonicalAssetIPLeavesInvalidInputAlone keeps canonicalAssetIP from
// widening what the write path accepts. A spelling net.ParseIP rejects ("  10.0.0.1  ",
// "127.000.000.001") must still fail validation and still be quoted as sent —
// trimming it into a valid address would be a behaviour change, not a dedup fix.
func TestCanonicalAssetIPLeavesInvalidInputAlone(t *testing.T) {
	accepted := []struct{ in, want string }{
		{"2001:db8::1", "2001:db8::1"},
		{"2001:0db8:0:0:0:0:0:1", "2001:db8::1"},
		{"2001:DB8::1", "2001:db8::1"},
		{"::ffff:1.2.3.4", "1.2.3.4"},
		{"127.0.0.1", "127.0.0.1"},
	}
	for _, c := range accepted {
		if got := canonicalAssetIP(c.in); got != c.want {
			t.Errorf("canonicalAssetIP(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	rejected := []string{"127.000.000.001", "  10.0.0.1  ", "0x7f.0.0.1", "example.com", ""}
	for _, in := range rejected {
		got := canonicalAssetIP(in)
		if got != in {
			t.Errorf("canonicalAssetIP(%q) = %q, want it returned unchanged", in, got)
		}
		if err := ValidateAssetIP(got); err == nil && in != "" {
			t.Errorf("ValidateAssetIP(%q) accepted a value the write path used to reject", in)
		}
	}
}
