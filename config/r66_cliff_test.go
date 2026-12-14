package config

import (
	"strings"
	"testing"
)

// Minimal trigger search: the 330-char real line costs 114 µs while its
// 200-char prefix costs 1 µs. Find which shape causes the cliff.
func TestR66FindCliff(t *testing.T) {
	cases := []struct {
		name string
		s    string
	}{
		{"short_quote_run", `a=` + `"` + strings.Repeat("x", 100)},
		{"long_quote_run_300", `a=` + `"` + strings.Repeat("x", 300)},
		{"long_quote_run_1000", `a=` + `"` + strings.Repeat("x", 1000)},
		{"no_quote_long", `a=` + strings.Repeat("x", 1000)},
		{"alnumdot_long_no_quote", `a=` + strings.Repeat("x.", 500)},
		{"alnumdot_long_with_quote", `a=` + `"` + strings.Repeat("x.", 500)},
		{"eq_run", `a=` + strings.Repeat("=", 300)},
		{"quote_then_sqlstate", `summary="Write {\"content\": \"$ErrorActionPreference = 'Continue'` + strings.Repeat("\\n", 100)},
	}
	for _, c := range cases {
		var sink string
		r := testing.Benchmark(func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				sink = RedactText(c.s)
			}
		})
		_ = sink
		t.Logf("len=%-5d %-26s %10d ns/op  %d allocs", len(c.s), c.name, r.NsPerOp(), r.AllocsPerOp())
	}
}

// Linear-vs-superlinear on a family that isolates the suspect construct:
// a delimiter ('='), then a quoted run that never closes.
func TestR66Scaling(t *testing.T) {
	for _, n := range []int{32, 64, 128, 192, 256, 320, 384, 512, 768, 1024, 2048} {
		s := `a=` + `"` + strings.Repeat("x", n)
		r := testing.Benchmark(func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				_ = RedactText(s)
			}
		})
		t.Logf("n=%-5d len=%-5d %12d ns/op", n, len(s), r.NsPerOp())
	}
}
