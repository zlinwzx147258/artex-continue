package config

import (
	"testing"
	"time"
)

// TestR66Attribution splits the real long-line corpus by which pass fires, so
// the report can say where the remaining time actually goes instead of quoting
// a single average. All numbers are batch timings (K lines / total), not
// single-shot, because the Windows monotonic tick is 515.9 µs.
func TestR66Attribution(t *testing.T) {
	lines := loadCorpus(t, corpusPath())

	var kwGate, hdrGate, jsonGate int
	for _, l := range lines {
		if containsByte(l, '=') && redactKeywordMayMatch(l) {
			kwGate++
		}
		if containsByte(l, ':') && redactHeaderMayMatch(l) {
			hdrGate++
		}
		if (containsByte(l, '{') || containsByte(l, '"')) && redactJSONKVMayMatch(l) {
			jsonGate++
		}
	}
	t.Logf("corpus %d lines; gate-true: keyword=%d header=%d json=%d",
		len(lines), kwGate, hdrGate, jsonGate)

	groups := map[string][]string{}
	for _, l := range lines {
		any := false
		if containsByte(l, '=') && redactKeywordMayMatch(l) {
			groups["kw_true"] = append(groups["kw_true"], l)
			any = true
		}
		if containsByte(l, ':') && redactHeaderMayMatch(l) {
			groups["hdr_true"] = append(groups["hdr_true"], l)
			any = true
		}
		if (containsByte(l, '{') || containsByte(l, '"')) && redactJSONKVMayMatch(l) {
			groups["json_true"] = append(groups["json_true"], l)
			any = true
		}
		if !any {
			groups["all_gates_false"] = append(groups["all_gates_false"], l)
		}
	}

	const passes = 3
	for _, name := range []string{"all_gates_false", "kw_true", "hdr_true", "json_true"} {
		g := groups[name]
		if len(g) == 0 {
			t.Logf("%-16s n=0", name)
			continue
		}
		t0 := time.Now()
		var sink int
		for p := 0; p < passes; p++ {
			for _, l := range g {
				sink += len(RedactText(l))
			}
		}
		d := time.Since(t0)
		t.Logf("%-16s n=%-6d %12.1f ns/line   (total %v over %d passes)", name, len(g),
			float64(d.Nanoseconds())/float64(passes*len(g)), d, passes)
		_ = sink
	}
}
