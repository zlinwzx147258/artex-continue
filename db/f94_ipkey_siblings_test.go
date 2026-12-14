package db

// F94 regression guard. F81 found that OCR 41 canonicalized IP literals only
// inside IPKey (db/nkey.go) — a function with no caller on the write path — so
// the fix never reached the table. The same shape recurs on the *sibling* write
// paths, which take the caller's raw ip string straight into the statement:
//
//   uq_av2_service_other is UNIQUE (COALESCE(domain,''), COALESCE(ip,''), port,
//   service_name), so two spellings of one address are two rows; and
//   calcCSegment derives the c_segment from the *raw* string, so an IPv4-mapped
//   literal ("::ffff:1.2.3.4") builds "::ffff:1.2.3.0/24", which PostgreSQL
//   rejects as cidr — the insert fails outright. UpsertIP escaped both only
//   because F81 normalizes before it validates (see f81_ip_dedup_test.go).
//
// These tests exercise the real write paths, not the helpers, for the same
// reason F81's do: a helper with no caller pins nothing.

import (
	"testing"
)

const f94Mapped = "::ffff:1.2.3.4"

// f94Spellings are two spellings of ONE address (2001:db8:77::1). The zero-padded
// form must keep all eight groups: "2001:0db8:0:0:0:0:0:1" is 2001:db8::1, a
// different host, and pairing it with the 77::1 form would be testing nothing.
const (
	f94Lit1 = "2001:db8:77::1"
	f94Lit2 = "2001:0DB8:77:0:0:0:0:1"
)

// f94Cleanup returns the cleanup closure. It must be deferred from the *test*
// body (not from a helper): a t.Cleanup callback runs after `defer d.Close()`,
// so it would hit a closed pool and vanish silently — the trap
// f81_ip_dedup_test.go documents.
func f94Cleanup(d *DB) func() {
	return func() {
		for _, lit := range []string{f94Mapped, "1.2.3.4", f94Lit1, f94Lit2} {
			d.Exec(`DELETE FROM assets WHERE ip = $1`, lit)
		}
		d.Exec(`DELETE FROM assets WHERE domain LIKE '%f94test%' OR url LIKE '%f94test%'`)
		d.Exec(`DELETE FROM assets WHERE root_domain LIKE '%f94test%'`)
	}
}

// TestF94OtherServiceDedupesIPSpellings: the F81 pattern on the non-HTTP service
// index. Same domain/port/service_name + one host written two ways must be one row.
func TestF94OtherServiceDedupesIPSpellings(t *testing.T) {
	d, av2, _ := testSetup(t)
	defer d.Close()
	defer f94Cleanup(d)()

	const lit1, lit2 = f94Lit1, f94Lit2

	id1, err := av2.UpsertOtherService(UpsertOtherServiceReq{
		Domain: "svc.f94test.net", IP: lit1, Port: 8443, ServiceName: "https",
	})
	if err != nil {
		t.Fatalf("UpsertOtherService(%q): %v", lit1, err)
	}
	id2, err := av2.UpsertOtherService(UpsertOtherServiceReq{
		Domain: "svc.f94test.net", IP: lit2, Port: 8443, ServiceName: "https",
	})
	if err != nil {
		t.Fatalf("UpsertOtherService(%q): %v (same host as %q)", lit2, err, lit1)
	}
	if id1 != id2 {
		t.Errorf("one host, two service rows: UpsertOtherService(%q)=%d, UpsertOtherService(%q)=%d",
			lit1, id1, lit2, id2)
	}
	var rows int
	if err := d.QueryRow(`SELECT count(*) FROM assets
WHERE type='service' AND service_type='other' AND domain='svc.f94test.net' AND port=8443`).Scan(&rows); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if rows != 1 {
		t.Errorf("%q and %q produced %d other-service assets, want 1", lit1, lit2, rows)
	}
}

// TestF94MappedIPLiteralWrites: calcCSegment runs on the raw ip string on these
// paths, so an IPv4-mapped literal must not be able to turn c_segment into a
// value PostgreSQL rejects as cidr. Before the fix each of these returned
// `invalid cidr value: "::ffff:1.2.3.0/24"` and the whole write was lost.
func TestF94MappedIPLiteralWrites(t *testing.T) {
	d, av2, _ := testSetup(t)
	defer d.Close()
	defer f94Cleanup(d)()

	if _, err := av2.UpsertHTTPService(UpsertHTTPServiceReq{
		URL: "https://svc.f94test.net/", IP: f94Mapped,
	}); err != nil {
		t.Errorf("UpsertHTTPService with IP=%q failed: %v", f94Mapped, err)
	}
	if _, err := av2.UpsertOtherService(UpsertOtherServiceReq{
		Domain: "svc.f94test.net", IP: f94Mapped, Port: 9999, ServiceName: "tcp",
	}); err != nil {
		t.Errorf("UpsertOtherService with IP=%q failed: %v", f94Mapped, err)
	}
	if _, err := av2.UpsertEndpoint(UpsertEndpointReq{
		URL: "https://svc.f94test.net/api/f94", Method: "GET", IP: f94Mapped,
	}); err != nil {
		t.Errorf("UpsertEndpoint with IP=%q failed: %v", f94Mapped, err)
	}

	// Whatever spelling went in, no non-canonical form may come out: the
	// service/endpoint ip column has to agree with the type='ip' row that
	// UpsertIP writes, or finding_assets.go's `a.ip = ANY($1)` joins miss it.
	var raw int
	if err := d.QueryRow(`SELECT count(*) FROM assets
WHERE type IN ('service','endpoint') AND ip = $1`, f94Mapped).Scan(&raw); err != nil {
		t.Fatalf("count raw spellings: %v", err)
	}
	if raw != 0 {
		t.Errorf("%d service/endpoint rows still store the unmapped spelling %q", raw, f94Mapped)
	}
}

// TestF94SubdomainRecordTypeCase: uq_av2_subdomain is UNIQUE (domain,
// COALESCE(record_type,”)) and DNS record-type mnemonics are case-insensitive
// (RFC 1035 §3.2.3), but the write path stored req.RecordType verbatim, so
// record_type "a" and "A" were two rows for one host. Same class as
// UpsertOtherService's service_name fold ("SSH" vs "ssh").
func TestF94SubdomainRecordTypeCase(t *testing.T) {
	d, av2, _ := testSetup(t)
	defer d.Close()
	defer f94Cleanup(d)()

	const host = "rt.f94test.net"

	id1, err := av2.UpsertSubdomain(UpsertSubdomainReq{Domain: host, RecordType: "a", RecordValue: []string{"9.9.9.9"}})
	if err != nil {
		t.Fatalf("UpsertSubdomain(record_type=a): %v", err)
	}
	id2, err := av2.UpsertSubdomain(UpsertSubdomainReq{Domain: host, RecordType: "A", RecordValue: []string{"9.9.9.9"}})
	if err != nil {
		t.Fatalf("UpsertSubdomain(record_type=A): %v", err)
	}
	if id1 != id2 {
		t.Errorf("one host, two subdomain rows: record_type \"a\"=%d, \"A\"=%d", id1, id2)
	}
	var rows int
	if err := d.QueryRow(`SELECT count(*) FROM assets
WHERE type='subdomain' AND domain=$1 AND record_type='A'`, host).Scan(&rows); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if rows != 1 {
		t.Errorf("record_type \"a\"+\"A\" produced %d subdomain rows, want 1", rows)
	}
}

// TestF94AppendIPHelpersMatchCanonicalRow pins the same silent-miss shape on the
// two exported append helpers, whose WHERE clause matched the ip column with the
// caller's raw spelling: a row stored canonically by UpsertIP (F81) is invisible
// to AppendIPPort("2001:0db8:...") and the UPDATE affects zero rows with no error.
func TestF94AppendIPHelpersMatchCanonicalRow(t *testing.T) {
	d, av2, _ := testSetup(t)
	defer d.Close()
	defer f94Cleanup(d)()

	const canonical, variant = f94Lit1, f94Lit2

	if _, err := av2.UpsertIP(UpsertIPReq{IP: canonical}); err != nil {
		t.Fatalf("UpsertIP(%q): %v", canonical, err)
	}
	if err := av2.AppendIPPort(variant, 8443, "https"); err != nil {
		t.Fatalf("AppendIPPort(%q): %v", variant, err)
	}
	if err := av2.AppendIPBoundDomain(variant, "svc.f94test.net"); err != nil {
		t.Fatalf("AppendIPBoundDomain(%q): %v", variant, err)
	}

	var ports, domains int
	if err := d.QueryRow(`SELECT cardinality(open_ports), cardinality(bound_domains)
FROM assets WHERE type='ip' AND ip=$1`, canonical).Scan(&ports, &domains); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if ports != 1 {
		t.Errorf("AppendIPPort(%q) missed the row stored as %q: open_ports=%d, want 1",
			variant, canonical, ports)
	}
	if domains != 1 {
		t.Errorf("AppendIPBoundDomain(%q) missed the row stored as %q: bound_domains=%d, want 1",
			variant, canonical, domains)
	}
}
