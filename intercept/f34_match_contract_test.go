package intercept

import (
	"testing"

	"github.com/Autumn-27/artex/db"
)

// The three-way contract: (matched=true) for a hit, (matched=false, err=nil) for
// an empty/no-match rule set, and a non-nil error when rules cannot be loaded.
// Folding the load error into "no rule matched" (as Match used to) made a DB blip
// look like an empty rule set, so the caller skipped every deny/ask rule and
// allowed the call — a silent fail-open of the whole intercept system.
func TestMatchThreeWayContract(t *testing.T) {
	i := &Interceptor{cached: []compiledRule{}, enabledTools: map[string]bool{}}
	dec, matched, err := i.Match("Bash", []byte(`{"command":"ls"}`))
	if err != nil {
		t.Fatalf("empty rule set must not error: %v", err)
	}
	if matched {
		t.Fatalf("empty rule set must not match: %+v", dec)
	}
}

// A matching rule still returns (Decision, true, nil) through the new signature.
func TestMatchReturnsRuleDecision(t *testing.T) {
	i := &Interceptor{
		cached: []compiledRule{{
			InterceptRule: db.InterceptRule{
				ID: 7, Name: "no-rm", Enabled: true, Action: "deny",
				MatchTarget: "tool_input", MatchType: "contains", Pattern: "rm -rf",
			},
		}},
		enabledTools: map[string]bool{},
	}
	dec, matched, err := i.Match("Bash", []byte(`{"command":"rm -rf /"}`))
	if err != nil || !matched {
		t.Fatalf("rule not matched: matched=%v err=%v", matched, err)
	}
	if dec.RuleID != 7 || dec.Action != "deny" {
		t.Fatalf("unexpected decision: %+v", dec)
	}
}
