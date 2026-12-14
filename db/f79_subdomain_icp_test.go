package db

import (
	"fmt"
	"testing"
	"time"
)

// f79Stamp is a per-run unique suffix; the db tests use time.Now().UnixNano()
// for the same purpose so repeated runs never collide on a unique index.
func f79Stamp() int64 { return time.Now().UnixNano() }

// TestF79SubdomainCarriesICPToRootDomain pins OCR 55. UpsertSubdomain resolved
// the owning company from req.ICP and wrote it on the subdomain row, but created
// the root-domain asset without that ICP. On a first-ever root domain the parent
// therefore ended up with no ICP and could land on a different company than its
// own child — one DNS answer described two different owners.
func TestF79SubdomainCarriesICPToRootDomain(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })

	// Unique domain + ICP per run so repeated runs cannot collide.
	suffix := fmt.Sprintf("f79-%d.test", f79Stamp())
	icp := fmt.Sprintf("京ICP备%d号-1", f79Stamp())

	as := d.Assets()
	subID, err := as.UpsertSubdomain(UpsertSubdomainReq{
		Domain:     "www." + suffix,
		RecordType: "CNAME",
		ICP:        icp,
	})
	if err != nil {
		t.Fatalf("UpsertSubdomain: %v", err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM assets WHERE id=$1`, subID)
		_, _ = d.Exec(`DELETE FROM assets WHERE type='root_domain' AND domain=$1`, suffix)
	})

	var subICP, rootICP string
	if err := d.QueryRow(`SELECT COALESCE(icp,'') FROM assets WHERE id=$1`, subID).Scan(&subICP); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT COALESCE(icp,'') FROM assets WHERE type='root_domain' AND domain=$1`, suffix).Scan(&rootICP); err != nil {
		t.Fatalf("root domain asset was not created: %v", err)
	}
	t.Logf("subdomain icp=%q root_domain icp=%q", subICP, rootICP)

	if rootICP != icp {
		t.Fatalf("root domain lost the ICP its subdomain was attributed with: root=%q, subdomain=%q, want both %q (OCR 55)",
			rootICP, subICP, icp)
	}
	if subICP != icp {
		t.Fatalf("subdomain icp=%q, want %q", subICP, icp)
	}
}

// TestF79RootDomainICPMergeDoesNotOverwrite checks the COALESCE guard the fix
// relies on: an existing ICP on the root domain must survive a later upsert that
// carries no ICP, so enriched data is not erased by a plain DNS write.
func TestF79RootDomainICPMergeDoesNotOverwrite(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })

	domain := fmt.Sprintf("f79-merge-%d.test", f79Stamp())
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM assets WHERE type='root_domain' AND domain=$1`, domain) })

	as := d.Assets()
	if _, err := as.UpsertRootDomain(UpsertRootDomainReq{Domain: domain, ICP: "first-icp"}); err != nil {
		t.Fatal(err)
	}
	if _, err := as.UpsertRootDomain(UpsertRootDomainReq{Domain: domain}); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := d.QueryRow(`SELECT COALESCE(icp,'') FROM assets WHERE type='root_domain' AND domain=$1`, domain).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "first-icp" {
		t.Fatalf("ICP was overwritten by a later ICP-less upsert: got %q, want %q", got, "first-icp")
	}
}
