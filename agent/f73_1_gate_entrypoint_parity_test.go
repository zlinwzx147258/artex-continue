package agent

import (
	"testing"

	"github.com/Autumn-27/artex/db"
)

// R73 probe — is the "malformed IP literal must reject the whole item" contract
// honoured on the agent entry point?
//
// db/asset_gate.go states the contract explicitly: AssetGateCandidates reports
// malformed=true for a literal such as 256.0.0.1, and EvaluateAssetGateInputs
// rejects the item because of it. The agent's insert_assets path does not go
// through that function: it has its own assetInterceptCandidates (agent-local,
// three-value return, no malformed signal) and then calls EvaluateAssetGate.
// This probe compares the two paths on the same input, with no DB involved.
func TestR73ProbeMalformedLiteralEntryPointDivergence(t *testing.T) {
	const bad = "256.0.0.1" // looks like IPv4, fails to parse: "self-declared IP" literal

	// --- path 1: agent's insert_assets extractor + EvaluateAssetGate ---
	domains, ips, urls := assetInterceptCandidates(assetInputItem{Type: "subdomain", Domain: bad})
	agentDecision := db.EvaluateAssetGate(nil, nil, domains, ips, urls)
	t.Logf("agent path : domains=%v ips=%v urls=%v -> allowed=%v reason=%q",
		domains, ips, urls, agentDecision.Allowed, agentDecision.Reason)

	// --- path 2: the shared db gate used by HTTP POST /api/assets and scope sync ---
	dbDomains, dbIPs, dbURLs, malformed := db.AssetGateCandidates(db.AssetGateInput{Domain: bad})
	dbDecision, idx := db.EvaluateAssetGateInputs(nil, nil, []db.AssetGateInput{{Domain: bad}})
	t.Logf("db path    : domains=%v ips=%v urls=%v malformed=%v -> allowed=%v idx=%d reason=%q",
		dbDomains, dbIPs, dbURLs, malformed, dbDecision.Allowed, idx, dbDecision.Reason)

	// Record the divergence as a fact rather than asserting one behaviour: this
	// probe documents an asymmetry, it does not encode which side is "correct".
	if agentDecision.Allowed && !dbDecision.Allowed {
		t.Logf("DIVERGENCE CONFIRMED: same item — agent path ACCEPTS, shared db path REJECTS (%s)",
			db.MalformedAssetTargetReason)
	}
	if !agentDecision.Allowed && dbDecision.Allowed {
		t.Logf("DIVERGENCE (reverse): agent path REJECTS, shared db path ACCEPTS")
	}
	if agentDecision.Allowed == dbDecision.Allowed {
		t.Logf("no divergence on %q: both paths allowed=%v", bad, agentDecision.Allowed)
	}
}

// TestR73ProbeNoRuleBypass pins down the SCOPE of the divergence above so it is
// not over-reported as a rule bypass. Both entry points evaluate the same rule
// sets against the same candidate strings; the only difference is the extra
// "malformed" rejection. This probe shows that with an actual blocking rule
// present, the agent path still blocks exactly what the db path blocks — so the
// divergence is limited to the malformed-only rejection, not to CIDR/IP matching.
func TestR73ProbeNoRuleBypass(t *testing.T) {
	block := []db.AssetInterceptRule{
		{Kind: "fuzzy_domain", Pattern: "256.0.0.1", Enabled: true},
	}
	item := assetInputItem{Type: "subdomain", Domain: "256.0.0.1"}

	domains, ips, urls := assetInterceptCandidates(item)
	agentD := db.EvaluateAssetGate(block, nil, domains, ips, urls)
	dbD, _ := db.EvaluateAssetGateInputs(block, nil, []db.AssetGateInput{{Domain: "256.0.0.1"}})
	t.Logf("with an explicit block rule: agent allowed=%v (%s) | db allowed=%v (%s)",
		agentD.Allowed, agentD.Reason, dbD.Allowed, dbD.Reason)

	if agentD.Allowed != dbD.Allowed {
		t.Errorf("agent allowed=%v but db allowed=%v — a rule IS bypassed on one path", agentD.Allowed, dbD.Allowed)
	} else {
		t.Logf("RULE PARITY HOLDS: both paths allowed=%v with a real rule present", agentD.Allowed)
	}

	// And the malformed-only case, for contrast, with NO rule configured.
	agentNo := db.EvaluateAssetGate(nil, nil, domains, ips, urls)
	dbNo, _ := db.EvaluateAssetGateInputs(nil, nil, []db.AssetGateInput{{Domain: "256.0.0.1"}})
	t.Logf("with NO rule configured:     agent allowed=%v | db allowed=%v", agentNo.Allowed, dbNo.Allowed)
}

// TestR73GreenAgentGateRejectsMalformedLiteral is the GREEN side of the R73 fix:
// it asserts the fixed entry-point sequence (EvaluateAssetGateInputs first, then
// EvaluateAssetGate) now rejects a malformed literal exactly where the shared db
// path does, while still accepting ordinary items and still honouring real rules.
//
// RED before the fix (measured): the pre-fix sequence was EvaluateAssetGate only,
// which returned allowed=true for Domain="256.0.0.1" (see
// TestR73ProbeMalformedLiteralEntryPointDivergence).
func TestR73GreenAgentGateRejectsMalformedLiteral(t *testing.T) {
	const bad = "256.0.0.1"

	// Mirrors the fixed loop body in insertAssets.
	decide := func(item assetInputItem, block []db.AssetInterceptRule) (bool, string) {
		domains, ips, urls := assetInterceptCandidates(item)
		gateItem := db.AssetGateInput{
			Domain:       item.Domain,
			BoundDomains: item.BoundDomains,
			IP:           item.IP,
			ServiceIP:    item.ServiceIP,
			URL:          item.URL,
		}
		if d, _ := db.EvaluateAssetGateInputs(block, nil, []db.AssetGateInput{gateItem}); !d.Allowed {
			return false, d.Reason
		}
		if d := db.EvaluateAssetGate(block, nil, domains, ips, urls); !d.Allowed {
			return false, d.Reason
		}
		return true, ""
	}

	// 1. malformed literal is now rejected on the agent path.
	if ok, reason := decide(assetInputItem{Type: "subdomain", Domain: bad}, nil); ok {
		t.Errorf("GREEN FAIL: malformed literal %q still accepted on agent path (reason=%q)", bad, reason)
	} else {
		t.Logf("GREEN: malformed literal %q rejected on agent path: %s", bad, reason)
	}

	// 2. an ordinary item is still accepted (no new false rejection).
	if ok, reason := decide(assetInputItem{Type: "subdomain", Domain: "example.com"}, nil); !ok {
		t.Errorf("REGRESSION: ordinary domain example.com now rejected: %q", reason)
	} else {
		t.Logf("GREEN: ordinary item still accepted")
	}

	// 3. a real rule still blocks (parity with the shared path).
	block := []db.AssetInterceptRule{{Kind: "exact_domain", Pattern: "evil.example.com", Enabled: true}}
	if ok, reason := decide(assetInputItem{Type: "subdomain", Domain: "evil.example.com"}, block); ok {
		t.Errorf("REGRESSION: blocking rule no longer honoured on agent path")
	} else {
		t.Logf("GREEN: blocking rule still honoured: %s", reason)
	}
}
