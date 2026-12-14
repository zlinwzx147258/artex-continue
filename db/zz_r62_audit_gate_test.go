package db

import (
	"net"
	"testing"
)

// R62 audit probe (review-only; no production code touched).
//
// Purpose: independently re-derive the asset-gate candidate semantics that
// asset_gate.go claims in its comments, instead of trusting the prose. Each
// subtest states the claim being checked and fails if the code disagrees.
//
// Named without a leading Test* collision risk: it lives in package db and only
// exercises exported/unexported helpers in that package.

func TestR62AuditGateClaims(t *testing.T) {
	t.Run("claim:tailing-dot-host-127.0.0.1. is an IP not a domain", func(t *testing.T) {
		// asset_gate.go:187-194 claims a single trailing dot is stripped and the
		// host still classifies as an IP (curl resolves 127.0.0.1. to 127.0.0.1).
		ip, lit, ok := NormalizeURIHostIP("127.0.0.1.")
		if !ok || ip == nil {
			t.Fatalf("127.0.0.1. not classified as IP: ok=%v ip=%v", ok, ip)
		}
		if lit != "127.0.0.1" {
			t.Fatalf("literal = %q, want 127.0.0.1", lit)
		}
	})

	t.Run("claim:FQDN example.com. is NOT rejected", func(t *testing.T) {
		// Same comment claims a normal DNS absolute name must not be misread as
		// a malformed IP (it would then be refused — a false positive on legit input).
		_, _, ok := NormalizeURIHostIP("example.com.")
		if ok {
			t.Fatalf("example.com. was treated as an IP literal (should fall through to domain)")
		}
		if isMalformedIPLiteral("example.com.") {
			t.Fatalf("example.com. flagged malformed — legit FQDN would be refused")
		}
	})

	t.Run("claim:v4-compatible ::7f00:1 normalizes to 127.0.0.1", func(t *testing.T) {
		ip, lit, ok := NormalizeURIHostIP("[::7f00:1]")
		if !ok || ip == nil {
			t.Fatalf("[::7f00:1] not classified as IP: ok=%v ip=%v", ok, ip)
		}
		if lit != "127.0.0.1" {
			t.Fatalf("literal = %q, want 127.0.0.1 (cidr/exact_ip rules need canonical form)", lit)
		}
	})

	t.Run("claim:::1 and :: keep IPv6 semantics", func(t *testing.T) {
		// v4CompatibleAsIPv4 excludes them; ::1 must stay IPv6 loopback.
		_, lit, ok := NormalizeURIHostIP("::1")
		if !ok || lit != "::1" {
			t.Fatalf("::1 => ok=%v lit=%q, want true/::1", ok, lit)
		}
		_, _, ok = NormalizeURIHostIP("::")
		if !ok {
			t.Fatalf(":: should still classify as an IP literal")
		}
	})

	t.Run("claim:legit domains are never malformed", func(t *testing.T) {
		// The malformed predicate is load-bearing: a false positive refuses a
		// whole asset row. Check the exact list the comment names.
		for _, d := range []string{"example.com", "sub.example.com", "localhost", "dead.beef", "face.book"} {
			if isMalformedIPLiteral(d) {
				t.Errorf("%q wrongly flagged malformed (would refuse a legit asset)", d)
			}
		}
	})

	t.Run("claim:malformed IP variants are refused", func(t *testing.T) {
		for _, s := range []string{"256.0.0.1", "1.2.3.4.5", "99999999999999999999999"} {
			if !isMalformedIPLiteral(s) {
				t.Errorf("%q not flagged malformed — gate would let it through", s)
			}
		}
	})

	// R62 FINDING (docs-vs-code mismatch, no bypass proven).
	//
	// asset_gate.go names "0x0x1" as a malformed-IP literal in THREE places
	// (the AssetGateCandidates doc comment, the isMalformedIPLiteral doc comment,
	// and the NormalizeURIHostIP contract comment). It is not treated as one.
	//
	// Why: looksLikeLegacyIPv4() requires every dot-separated part to be either
	// all-decimal or 0x+hex. "0x0x1" has a literal 'x' after the "0x" prefix, so
	// legacyIPv4PartShape rejects it, looksLikeLegacyIPv4 returns false, and
	// NormalizeURIHostIP returns ok=false — i.e. "treat as a DOMAIN", never the
	// "ok but ip==nil" malformed branch the comment describes.
	//
	// This is asserted as the OBSERVED behaviour so a future change is noticed,
	// and it is NOT exploitable: inet_aton/curl do not resolve "0x0x1" to an
	// address either ("0x0" then a trailing "x1" fails), so classifying it as a
	// domain matches what a client would do. The defect is that the comment
	// overstates the guard's coverage; see the R62 report.
	t.Run("finding:0x0x1 is a domain, though comments call it malformed", func(t *testing.T) {
		if isMalformedIPLiteral("0x0x1") {
			t.Errorf("0x0x1 is NOW flagged malformed — comments and code agree; drop the R62 finding")
		}
		// It must at least not be silently misread as a usable IP candidate.
		if got := assetDomainIPCandidates("0x0x1"); len(got) != 0 {
			t.Errorf("0x0x1 produced IP candidates %v — it must not enter cidr/exact_ip matching", got)
		}
		// The genuinely dangerous mixed-hex forms must still normalize.
		if _, lit, ok := NormalizeURIHostIP("0x7f.0x0.0x0.0x1"); !ok || lit != "127.0.0.1" {
			t.Errorf("0x7f.0x0.0x0.0x1 => ok=%v lit=%q, want true/127.0.0.1", ok, lit)
		}
	})

	t.Run("claim:single-label integer is an IP (2130706433 -> 127.0.0.1)", func(t *testing.T) {
		// The bypass F53/R29 found. If this regresses, the whole harden is void.
		ip, lit, ok := NormalizeURIHostIP("2130706433")
		if !ok || ip == nil || lit != "127.0.0.1" {
			t.Fatalf("2130706433 => ok=%v ip=%v lit=%q, want true/127.0.0.1", ok, ip, lit)
		}
	})

	t.Run("claim:overlong last segment inet_aton math is bounded", func(t *testing.T) {
		// parseLegacyIPv4 gives the final segment the remaining bits. "127.1"
		// must give 127.0.0.1, and an out-of-range tail must fail (not truncate).
		ip, _, ok := NormalizeURIHostIP("127.1")
		if !ok || ip == nil || ip.String() != "127.0.0.1" {
			t.Fatalf("127.1 => ok=%v ip=%v, want 127.0.0.1", ok, ip)
		}
		// 4 segments each <=255 is fine; the 5-segment form must be malformed.
		if _, _, ok := NormalizeURIHostIP("1.2.3.4.5"); !ok {
			t.Fatalf("1.2.3.4.5 should classify as ok-but-nil (malformed)")
		}
	})
}

// TestR62AuditCIDRHelpers pins the containment/intersection arithmetic directly,
// because a sign error there silently opens the whitelist bypass F112 fixed.
func TestR62AuditCIDRHelpers(t *testing.T) {
	_, allow, err := net.ParseCIDR("10.0.0.0/24")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("claim:allow /24 must NOT contain /20", func(t *testing.T) {
		_, wide, _ := net.ParseCIDR("10.0.0.0/20")
		if cidrNetContains(allow, wide) {
			t.Fatalf("cidrNetContains(/24, /20)=true — whitelist bypass is back")
		}
	})

	t.Run("claim:allow /24 DOES contain /25 inside it", func(t *testing.T) {
		_, narrow, _ := net.ParseCIDR("10.0.0.128/25")
		if !cidrNetContains(allow, narrow) {
			t.Fatalf("cidrNetContains(/24, /25)=false — legit in-range scope now refused")
		}
	})

	t.Run("claim:partial overlap is NOT containment but IS intersection", func(t *testing.T) {
		_, a, _ := net.ParseCIDR("100.65.7.0/24")
		_, b, _ := net.ParseCIDR("100.65.7.128/25")
		if !cidrNetContains(a, b) {
			// /25 is inside /24, so this one IS containment; keep it honest.
			t.Fatalf("100.65.7.0/24 should contain 100.65.7.128/25")
		}
		_, wide, _ := net.ParseCIDR("100.65.0.0/16")
		if cidrNetContains(a, wide) {
			t.Fatalf("/24 must not contain /16")
		}
		if !cidrNetIntersects(a, wide) {
			t.Fatalf("/24 should intersect /16")
		}
	})

	t.Run("claim:disjoint networks do not intersect", func(t *testing.T) {
		_, x, _ := net.ParseCIDR("100.65.0.0/24")
		_, y, _ := net.ParseCIDR("100.65.7.0/24")
		if cidrNetIntersects(x, y) {
			t.Fatalf("100.65.0.0/24 vs 100.65.7.0/24 must be disjoint")
		}
	})

	t.Run("claim:cross-family never intersects", func(t *testing.T) {
		_, v4, _ := net.ParseCIDR("10.0.0.0/8")
		_, v6, _ := net.ParseCIDR("::/0")
		if cidrNetIntersects(v4, v6) {
			t.Fatalf("IPv4 must not intersect IPv6")
		}
		if cidrNetContains(v4, v6) {
			t.Fatalf("IPv4 must not contain IPv6")
		}
	})

	t.Run("claim:malformed CIDR candidate is nil (not a degrade path)", func(t *testing.T) {
		for _, s := range []string{"10.0.0.0/33", "10.0.0.0//8", "http://10.0.0.0/8", "", "a b/8"} {
			if cidrCandidateNet(s) != nil {
				t.Errorf("cidrCandidateNet(%q) != nil — malformed text became a match candidate", s)
			}
		}
	})
}

// TestR62AuditExceedsAllowGuard pins cidrCandidateExceedsAllow, the F112 guard
// itself: the wider network's *address* candidate must not carry the whole /20 in.
func TestR62AuditExceedsAllowGuard(t *testing.T) {
	_, rule, err := net.ParseCIDR("10.0.0.0/24")
	if err != nil {
		t.Fatal(err)
	}
	// Exactly the F112 shape: scope cidr 10.0.0.0/20 yields candidates
	// {CIDR text, network address}. The address 10.0.0.0 IS inside 10.0.0.0/24,
	// so without the guard the item would be allowed.
	cands := []string{"10.0.0.0/20", "10.0.0.0"}
	raw, exceeded := cidrCandidateExceedsAllow(rule, cands)
	if !exceeded {
		t.Fatalf("guard did not fire for %v against 10.0.0.0/24 — F112 bypass is back", cands)
	}
	if raw != "10.0.0.0/20" {
		t.Fatalf("guard reported %q, want the offending CIDR 10.0.0.0/20", raw)
	}
	// A genuinely contained scope must still pass (no over-refusal).
	inRange := []string{"10.0.0.0/25", "10.0.0.0"}
	if _, exceeded := cidrCandidateExceedsAllow(rule, inRange); exceeded {
		t.Fatalf("guard over-refused a fully contained scope %v", inRange)
	}
}
