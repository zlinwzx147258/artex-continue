package db

import "testing"

// R113 — independent count of R107's 15 vectors, so "15/15" is a measured number
// rather than the test merely not failing.
func TestR113R107VectorCountIndependently(t *testing.T) {
	vectors := []AssetGateInput{
		{Domain: "127.0.0.1"}, {URL: "http://127.0.0.1/"},
		{Domain: "2130706433"}, {URL: "http://2130706433/secret"},
		{Domain: "::1"}, {Domain: "0:0:0:0:0:0:0:1"},
		{Domain: "localhost"}, {Domain: "169.254.169.254"},
		{Domain: "0.0.0.0"}, {Domain: "224.0.0.1"},
		{Domain: "ff00::1"}, {Domain: "evil.gov.cn"},
		{Domain: "a.edu.cn"}, {Domain: "exam.gov"}, {Domain: "x.edu"},
	}
	if len(vectors) != 15 {
		t.Fatalf("vector set must be 15, got %d", len(vectors))
	}
	blocked := 0
	for _, v := range vectors {
		if !f160Allowed(t, v) {
			blocked++
		} else {
			t.Errorf("R113: vector %+v ALLOWED", v)
		}
	}
	t.Logf("R113 independent count: %d/15 rejected", blocked)
	if blocked != 15 {
		t.Fatalf("want 15/15 rejected, got %d/15", blocked)
	}
}
