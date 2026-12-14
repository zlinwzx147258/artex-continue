package db

import "testing"

// TestF84MalformedHostRejectsWholeInput pins the R49-confirmed contract mismatch:
// NormalizeURIHostIP documents "malformed → the caller must reject the whole input",
// but AssetGateCandidates only dropped the host and EvaluateAssetGateInputs then
// judged the remaining fields. A malformed target therefore slipped through as long
// as the rest of the item looked harmless (url rules still saw the raw URL).
//
// R46 measured that these spellings cannot actually be dialled (inet_aton and
// net.ParseIP both reject them), so this is contract consistency, not a live SSRF.
func TestF84MalformedHostRejectsWholeInput(t *testing.T) {
	for _, url := range []string{
		"http://256.0.0.1:8080/x",
		"http://1.2.3.4.5/x",
		"http://0x1fffffff00/x",
	} {
		// The fact must be reported (this is what the fix added).
		_, _, _, malformed := AssetGateCandidates(AssetGateInput{URL: url})
		if !malformed {
			t.Fatalf("%s: malformed 标志未置位，调用方无法整条拒绝", url)
		}
		// And the whole input must be rejected even with NO block rules at all —
		// previously the empty rule set allowed it (silent drop → allow).
		d, idx := EvaluateAssetGateInputs(nil, nil, []AssetGateInput{{URL: url}})
		if d.Allowed || idx != 0 {
			t.Fatalf("%s: 畸形 host 被静默丢弃后放行 (allowed=%v idx=%d)", url, d.Allowed, idx)
		}
		if d.Reason == "" {
			t.Fatalf("%s: 拒绝必须带可读原因", url)
		}
	}

	// A batch is rejected as a whole, at the offending index, like every other
	// gate refusal (the callers rely on idx to name the asset).
	items := []AssetGateInput{
		{Domain: "ok.example.com"},
		{URL: "http://256.0.0.1/x"},
		{Domain: "also.example.com"},
	}
	d, idx := EvaluateAssetGateInputs(nil, nil, items)
	if d.Allowed || idx != 1 {
		t.Fatalf("批量判定应在下标 1 整条拒绝, allowed=%v idx=%d", d.Allowed, idx)
	}

	// Legitimate inputs are untouched: a normal domain and a normal IP still pass
	// with no rules, and a real block rule still wins with its own reason.
	d, idx = EvaluateAssetGateInputs(nil, nil, []AssetGateInput{{Domain: "ok.example.com", URL: "https://ok.example.com/x"}})
	if !d.Allowed || idx != -1 {
		t.Fatalf("正常域名被误拒: allowed=%v idx=%d reason=%s", d.Allowed, idx, d.Reason)
	}
	d, idx = EvaluateAssetGateInputs([]AssetInterceptRule{rule("cidr", "127.0.0.0/8", true)}, nil,
		[]AssetGateInput{{IP: "127.0.0.1"}})
	if d.Allowed {
		t.Fatalf("真实拦截规则仍须生效, idx=%d", idx)
	}
	if d.Reason == MalformedAssetTargetReason {
		t.Fatal("命中拦截规则的原因不能被畸形提示顶掉")
	}
}
