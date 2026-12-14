package intercept

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// f66LegacyRuleMatches is a verbatim copy of ruleMatches BEFORE the F66 fix:
// it converts the input inside itself, i.e. once per rule. It is the reference
// implementation the hoisted version must remain equivalent to.
func f66LegacyRuleMatches(r compiledRule, toolName string, input []byte) bool {
	var subject string
	switch r.MatchTarget {
	case "tool_name":
		subject = toolName
	case "tool_input":
		subject = string(input)
	default:
		return false
	}
	if r.MatchType == "regex" {
		return r.re != nil && r.re.MatchString(subject)
	}
	return strings.Contains(subject, r.Pattern)
}

// TestF66HoistIsSemanticallyEquivalent differential-tests Match against the
// legacy per-rule implementation over a matrix of rule shapes and inputs. The
// fix is only safe because every rule converts the same []byte with the same
// identity conversion; if a rule ever depended on a per-rule transformation,
// this test would catch the divergence.
func TestF66HoistIsSemanticallyEquivalent(t *testing.T) {
	type ruleSpec struct {
		target, matchType, pattern, action string
	}
	targets := []string{"tool_input", "tool_name", "bogus_target"}
	patterns := []string{"", "a", "rm -rf", "%s", "Bash", `^a.*z$`, `[0-9]+`, `(?i)RM`, `\x00`}
	inputs := []string{
		``,
		`{}`,
		`{"command":"rm -rf /"}`,
		`{"a":"z"}`,
		`{"n":12345}`,
		`{"cmd":"RM -RF /tmp"}`,
		`{"s":"a\u0000b"}`,
		`{"unicode":"中文 rm -rf","pad":"` + strings.Repeat("x", 300) + `"}`,
		"not json at all",
	}
	toolNames := []string{"Bash", "Write", "bogus tool"}

	var specs []ruleSpec
	for _, tg := range targets {
		for _, p := range patterns {
			for _, mt := range []string{"contains", "regex"} {
				specs = append(specs, ruleSpec{target: tg, matchType: mt, pattern: p, action: "deny"})
			}
		}
	}

	for _, spec := range specs {
		// Build one legacy rule and one compiled rule sharing the spec.
		var re *regexp.Regexp
		if spec.matchType == "regex" {
			c, err := regexp.Compile(spec.pattern)
			if err != nil {
				continue // mirrored by cr.re == nil (bad regexes are skipped at load)
			}
			re = c
		}
		cr := compiledRule{InterceptRule: db.InterceptRule{
			Enabled: true, Action: spec.action, MatchTarget: spec.target,
			MatchType: spec.matchType, Pattern: spec.pattern,
		}, re: re}

		for _, in := range inputs {
			for _, tn := range toolNames {
				want := f66LegacyRuleMatches(cr, tn, []byte(in))
				i := &Interceptor{cached: []compiledRule{cr}, enabledTools: map[string]bool{}}
				_, got, err := i.Match(tn, []byte(in))
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got != want {
					t.Fatalf("divergence: target=%q type=%q pattern=%q input=%q tool=%q: hoisted=%v legacy=%v",
						spec.target, spec.matchType, spec.pattern, in, tn, got, want)
				}
			}
		}
	}

	// Multi-rule sets: the hoisted conversion must still find the FIRST match in
	// the same priority order the legacy loop did.
	for _, in := range inputs {
		rules := make([]compiledRule, 0, len(specs))
		for _, s := range specs {
			var re *regexp.Regexp
			if s.matchType == "regex" {
				c, err := regexp.Compile(s.pattern)
				if err != nil {
					continue
				}
				re = c
			}
			rules = append(rules, compiledRule{InterceptRule: db.InterceptRule{
				ID: int64(len(rules) + 1), Name: fmt.Sprintf("r%d", len(rules)+1), Enabled: true,
				Action: s.action, MatchTarget: s.target, MatchType: s.matchType, Pattern: s.pattern,
			}, re: re})
		}
		i := &Interceptor{cached: rules, enabledTools: map[string]bool{}}
		dec, got, err := i.Match("Bash", []byte(in))
		if err != nil {
			t.Fatalf("unexpected error on full set: %v", err)
		}
		wantIdx := 0
		for k, r := range rules {
			if f66LegacyRuleMatches(r, "Bash", []byte(in)) {
				wantIdx = k + 1
				break
			}
		}
		if wantIdx == 0 {
			if got {
				t.Fatalf("input %q matched nothing in legacy but matched %+v", in, dec)
			}
			continue
		}
		if !got || dec.RuleID != rules[wantIdx-1].ID {
			t.Fatalf("input %q: hoisted picked %+v (matched=%v), legacy would pick rule ID %d",
				in, dec, got, rules[wantIdx-1].ID)
		}
	}
}

// TestF66ToolNameOnlyRulesDoNotCopyInput pins the lazy conversion: a rule set
// that only inspects tool_name must not copy the tool input at all. An eager
// `inputStr := string(input)` before the loop would allocate a copy of e.g. a
// multi-megabyte Write payload for every such rule set — a regression the old
// per-rule code did not have, because it never touched the input.
func TestF66ToolNameOnlyRulesDoNotCopyInput(t *testing.T) {
	rules := make([]compiledRule, 0, 20)
	for k := 0; k < 20; k++ {
		rules = append(rules, compiledRule{InterceptRule: db.InterceptRule{
			ID: int64(k + 1), Enabled: true, Action: "deny",
			MatchTarget: "tool_name", MatchType: "contains", Pattern: "no-such-tool",
		}})
	}
	i := &Interceptor{cached: rules, enabledTools: map[string]bool{}}
	huge := []byte(`{"body":"` + strings.Repeat("A", 1<<20) + `"}`)

	allocs := testing.AllocsPerRun(50, func() {
		if _, matched, err := i.Match("Bash", huge); err != nil || matched {
			t.Fatalf("tool_name-only set: matched=%v err=%v", matched, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("tool_name-only rule set allocated %v times per Match; the input was copied unnecessarily", allocs)
	}
}

// TestF66ToolInputStillMatchesAfterHoist is the direct behavioural guard: the
// hoisted string must still be the thing the rules match against.
func TestF66ToolInputStillMatchesAfterHoist(t *testing.T) {
	i := New(nil) // no DB: the cache is pre-set below so rules() never loads.
	i.cached = []compiledRule{
		{InterceptRule: db.InterceptRule{ID: 1, Name: "name-rule", Enabled: true, Action: "deny",
			MatchTarget: "tool_name", MatchType: "contains", Pattern: "ash"}},
		{InterceptRule: db.InterceptRule{ID: 2, Name: "input-rule", Enabled: true, Action: "ask",
			MatchTarget: "tool_input", MatchType: "contains", Pattern: "rm -rf"}},
	}
	i.enabledTools = map[string]bool{}

	dec, matched, err := i.Match("Bash", []byte(`{"command":"rm -rf /"}`))
	if err != nil || !matched || dec.RuleID != 1 {
		t.Fatalf("first (tool_name) rule must win: matched=%v dec=%+v err=%v", matched, dec, err)
	}
	// "Write" does not contain "ash", so the tool_name rule is skipped and the
	// tool_input rule decides — this is what proves the hoisted string is used.
	dec, matched, err = i.Match("Write", []byte(`{"command":"rm -rf /"}`))
	if err != nil || !matched || dec.RuleID != 2 || dec.Action != "ask" {
		t.Fatalf("tool_input rule must match after hoist: matched=%v dec=%+v err=%v", matched, dec, err)
	}
	_, matched, err = i.Match("Write", []byte(`{"command":"ls"}`))
	if err != nil || matched {
		t.Fatalf("non-matching input must not match: matched=%v err=%v", matched, err)
	}
}
