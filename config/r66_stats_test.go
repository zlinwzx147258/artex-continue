package config

import (
	"sort"
	"testing"
	"time"
)

// TestR66CorpusStats makes the benchmark averages honest: how many real lines
// reach the regex at all, and what the per-line cost distribution looks like.
// Single-shot times are quantized at the 515.9 µs Windows monotonic tick, so
// per-line figures below are only reported where they exceed that quantum; the
// aggregate is a batch measurement (K lines / total time), which is not.
func TestR66CorpusStats(t *testing.T) {
	lines := loadCorpus(t, corpusPath())
	var total, withEq, withColon, predTrue int
	var bytes int
	for _, l := range lines {
		bytes += len(l)
		total++
		if containsByte(l, '=') {
			withEq++
		}
		if containsByte(l, ':') {
			withColon++
		}
		if redactKeywordMayMatch(l) {
			predTrue++
		}
	}
	t.Logf("corpus: %d lines, avg %d B, max %d B", total, bytes/total, maxLen(lines))
	t.Logf("  contains '='        : %6d (%.1f%%)", withEq, pct(withEq, total))
	t.Logf("  contains ':'        : %6d (%.1f%%)", withColon, pct(withColon, total))
	t.Logf("  F101 predicate TRUE : %6d (%.2f%%)  <-- these pay the regex", predTrue, pct(predTrue, total))

	// Batch measurement: 20 passes over the whole corpus, one timing.
	const passes = 20
	t0 := time.Now()
	var sink int
	for p := 0; p < passes; p++ {
		for _, l := range lines {
			sink += len(RedactText(l))
		}
	}
	d := time.Since(t0)
	perLine := float64(d.Nanoseconds()) / float64(passes*total)
	t.Logf("gated   batch: %d lines x %d passes in %v -> %.1f ns/line (aggregate, above the 515.9us quantum)", total, passes, d, perLine)

	t0 = time.Now()
	for p := 0; p < passes; p++ {
		for _, l := range lines {
			sink += len(redactTextPreF109(l))
		}
	}
	d2 := time.Since(t0)
	perLine2 := float64(d2.Nanoseconds()) / float64(passes*total)
	t.Logf("preF109 batch: %v -> %.1f ns/line", d2, perLine2)
	t.Logf("speed-up on this corpus: %.2fx", perLine2/perLine)
	_ = sink
}

func containsByte(s string, b byte) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return true
		}
	}
	return false
}

func maxLen(xs []string) int {
	m := 0
	for _, x := range xs {
		if len(x) > m {
			m = len(x)
		}
	}
	return m
}

func pct(a, b int) float64 { return float64(a) * 100 / float64(b) }

var _ = sort.Ints
