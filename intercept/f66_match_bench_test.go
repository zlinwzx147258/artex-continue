package intercept

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// F66 benchmarks pin the allocation cost of Interceptor.Match on the hot
// PreToolUse path. Before the fix, ruleMatches did `string(input)` inside the
// per-rule loop, so an N-rule rule set copied the input N times.
//
// Rule shape is deliberately the one F47 measured: every rule targets
// tool_input (a rule targeting tool_name never converts the input, so it would
// not show up in the alloc count). A mixed contains/regex set is used because
// both match types convert the input — the cost is per rule, not per match type.
// 84 bytes lands in Go's 96-byte size class, so 20 copies cost 1920B — the
// exact figure F47 measured. Keep this invariant: it makes the numbers
// comparable with that baseline.
const f66InputSize = 84

var f66Input = []byte(`{"command":"ls -la /tmp && echo done","cwd":"/home/user","timeout":30000,"desc":"x"}`)

// newF66Interceptor builds an Interceptor whose rule cache is pre-populated, so
// the benchmark measures matching only and never touches the DB. Rules are
// ordered so that none of them match f66Input (worst case: every rule is
// evaluated).
func newF66Interceptor(n int) *Interceptor {
	rules := make([]compiledRule, 0, n)
	for k := 0; k < n; k++ {
		pattern := fmt.Sprintf("no-such-substring-%d", k)
		matchType := "contains"
		var re *regexp.Regexp
		if k%4 == 0 {
			// Every 4th rule is regex, so both branches of ruleMatches are exercised.
			matchType = "regex"
			pattern = "^zzz-no-such-substring-" + fmt.Sprint(k)
			re = regexp.MustCompile(pattern)
		}
		rules = append(rules, compiledRule{
			InterceptRule: db.InterceptRule{
				ID: int64(k + 1), Name: fmt.Sprintf("bench-rule-%d", k), Enabled: true,
				Action: "deny", MatchTarget: "tool_input", MatchType: matchType, Pattern: pattern,
			},
			re: re,
		})
	}
	return &Interceptor{cached: rules, enabledTools: map[string]bool{}}
}

func BenchmarkMatchEmptyRules(b *testing.B) {
	i := &Interceptor{cached: []compiledRule{}, enabledTools: map[string]bool{}}
	if len(f66Input) != f66InputSize {
		b.Fatalf("input length %d != %d; the F47 baseline was measured at this size", len(f66Input), f66InputSize)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		if _, matched, err := i.Match("Bash", f66Input); err != nil || matched {
			b.Fatalf("empty rule set: matched=%v err=%v", matched, err)
		}
	}
}

func BenchmarkMatch20Rules(b *testing.B) {
	i := newF66Interceptor(20)
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		if _, matched, err := i.Match("Bash", f66Input); err != nil || matched {
			b.Fatalf("20-rule set: matched=%v err=%v", matched, err)
		}
	}
}

// BenchmarkMatchToolNameOnlyRules covers the rule set that never needs the
// input at all. It exists to prove the hoisted conversion is lazy: an eager
// `string(input)` would show 1 alloc/op here, the lazy form must show 0.
func BenchmarkMatchToolNameOnlyRules(b *testing.B) {
	rules := make([]compiledRule, 0, 20)
	for k := 0; k < 20; k++ {
		rules = append(rules, compiledRule{InterceptRule: db.InterceptRule{
			ID: int64(k + 1), Name: fmt.Sprintf("bench-tn-%d", k), Enabled: true, Action: "deny",
			MatchTarget: "tool_name", MatchType: "contains", Pattern: fmt.Sprintf("no-such-tool-%d", k),
		}})
	}
	i := &Interceptor{cached: rules, enabledTools: map[string]bool{}}
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		if _, matched, err := i.Match("Bash", f66Input); err != nil || matched {
			b.Fatalf("tool_name-only rule set: matched=%v err=%v", matched, err)
		}
	}
}

// BenchmarkMatch20RulesContains is the pure contains variant of the rule set
// above, kept so the numbers can be compared with a rule set that has no regex
// at all (regex adds constant matching cost that is not part of the alloc fix).
func BenchmarkMatch20RulesContains(b *testing.B) {
	rules := make([]compiledRule, 0, 20)
	for k := 0; k < 20; k++ {
		rules = append(rules, compiledRule{InterceptRule: db.InterceptRule{
			ID: int64(k + 1), Name: fmt.Sprintf("bench-c-%d", k), Enabled: true, Action: "deny",
			MatchTarget: "tool_input", MatchType: "contains", Pattern: fmt.Sprintf("no-such-substring-%d", k),
		}})
	}
	i := &Interceptor{cached: rules, enabledTools: map[string]bool{}}
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		if _, matched, err := i.Match("Bash", f66Input); err != nil || matched {
			b.Fatalf("20-contains-rule set: matched=%v err=%v", matched, err)
		}
	}
}
