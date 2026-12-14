package agent

import (
	"context"
	"encoding/json"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
)

// TestF40BuiltinSeedsAreUniqueAndResolvable pins the tool-catalog registration
// invariants that nothing else asserts. BuiltinToolSeeds merges every agent's base
// tool list into one catalog keyed by CoreTool.Name(), and ToolResolve later
// indexes that catalog by the same name — so a duplicate Name() is not cosmetic:
//
//   - two rows for one name seed a single tools row (key is UNIQUE, SeedTool is
//     first-insert-only), so the second's code defaults never reach the DB;
//   - at assembly time byKey[name] keeps whichever row a map iteration produced
//     last, making the effective description/schema/binding nondeterministic.
//
// A name offered by an agent but absent from the catalog is the mirror failure:
// ToolResolve finds no row, drops the tool unconditionally (the "bind to nobody"
// path), and the tools page still advertises it — invisible from both ends.
func TestF40BuiltinSeedsAreUniqueAndResolvable(t *testing.T) {
	seeds := BuiltinToolSeeds()
	if len(seeds) == 0 {
		t.Fatal("BuiltinToolSeeds returned nothing")
	}

	knownAgents := map[string]bool{
		"mainagent": true, "planner": true, "worker": true,
		"goals": true, "auto": true, "pentest": true,
		"general_mainagent": true, "general_goals": true, "general_planner": true,
		"general_worker": true, "general_assistant": true,
	}
	seen := make(map[string]bool, len(seeds))
	byName := make(map[string]ToolSeed, len(seeds))
	for _, s := range seeds {
		if s.Key == "" {
			t.Fatalf("seed with empty key: %+v", s)
		}
		if seen[s.Key] {
			t.Fatalf("duplicate tool key %q — ToolResolve would pick one of the two rows arbitrarily", s.Key)
		}
		seen[s.Key] = true
		byName[s.Key] = s
		if s.Desc == "" {
			t.Errorf("tool %q seeded with an empty description (that is what the model reads)", s.Key)
		}
		if len(s.Schema) == 0 {
			t.Errorf("tool %q seeded with an empty schema", s.Key)
		}
		for _, a := range s.Agents {
			if !knownAgents[a] {
				t.Errorf("tool %q bound to unknown agent %q", s.Key, a)
			}
		}
		// defaultUnbound tools are catalogued but bound to nobody by design; seeding
		// a binding would hand the model a tool the design deliberately withholds.
		if defaultUnbound[s.Key] && len(s.Agents) != 0 {
			t.Errorf("default-unbound tool %q seeded with bindings %v", s.Key, s.Agents)
		}
	}

	for agentKey, tools := range builtinToolsByAgent() {
		if len(tools) == 0 {
			t.Errorf("agent %q has an empty base tool list", agentKey)
		}
		for _, tool := range tools {
			if tool == nil {
				t.Errorf("agent %q has a nil tool entry", agentKey)
				continue
			}
			if _, ok := byName[tool.Name()]; !ok {
				t.Errorf("agent %q offers tool %q that BuiltinToolSeeds never seeded", agentKey, tool.Name())
			}
		}
	}

	// goal_met is the one tool the design ships unbound; assert it is really in the
	// catalog so the unbound assertions above cannot pass vacuously after a rename.
	if _, ok := byName["goal_met"]; !ok {
		t.Errorf("goal_met missing from the catalog: the defaultUnbound contract is untested")
	}
}

// TestF40CatalogAgentsFollowFixedOrder checks the Agents column's ordering: it is
// built in the fixed order mainagent, goals, planner, worker, auto, pentest. The UI
// renders bindings in this order and RefreshToolDefaults preserves the stored array,
// so an accidental map iteration here would reshuffle every agent's bindings between
// releases without changing any count.
func TestF40CatalogAgentsFollowFixedOrder(t *testing.T) {
	order := map[string]int{
		"mainagent": 0, "goals": 1, "planner": 2, "worker": 3, "auto": 4, "pentest": 5,
		"general_mainagent": 6, "general_goals": 7, "general_planner": 8, "general_worker": 9, "general_assistant": 10,
	}
	for _, s := range BuiltinToolSeeds() {
		prev := -1
		for _, a := range s.Agents {
			rank, ok := order[a]
			if !ok {
				t.Fatalf("tool %q has unexpected agent %q", s.Key, a)
			}
			if rank <= prev {
				t.Fatalf("tool %q agents not in seed order: %v", s.Key, s.Agents)
			}
			prev = rank
		}
	}
}

// TestF40DecorateToolKeepsNameAndHandler pins that the DB-override layer changes
// ONLY what the model reads. Name is the identity ToolResolve indexes by
// (byKey[t.Name()] → row) and the key the tools page edits; Call must still reach
// the original handler. A refactor that "decorated" name or routed Call elsewhere
// would keep working at runtime while silently binding the wrong row to the tool.
func TestF40DecorateToolKeepsNameAndHandler(t *testing.T) {
	called := 0
	inner := actool.Build(actool.Spec{
		Name:        "list_facts",
		Description: "code default",
		Schema:      map[string]any{"type": "object"},
		Run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
			called++
			return actool.Text("ok"), nil
		},
	})

	dec := DecorateTool(inner, "db override", map[string]any{"type": "object", "properties": map[string]any{}})
	if dec.Name() != "list_facts" {
		t.Fatalf("decorated Name()=%q — the catalog key must not move", dec.Name())
	}
	if dec.Description() != "db override" {
		t.Fatalf("decorated Description()=%q, want the DB override", dec.Description())
	}
	if _, err := dec.Call(context.Background(), json.RawMessage(`{}`), nil); err != nil {
		t.Fatalf("decorated Call: %v", err)
	}
	if called != 1 {
		t.Fatalf("decorated Call reached the handler %d times, want 1", called)
	}

	// Empty overrides fall back to the code defaults rather than blanking the tool.
	fallback := DecorateTool(inner, "", nil)
	if fallback.Description() != "code default" {
		t.Fatalf("empty desc override did not fall back: %q", fallback.Description())
	}
	if len(fallback.InputSchema()) == 0 {
		t.Fatalf("empty schema override did not fall back")
	}
}

// TestF40InjectDefaultsSurvivesNullInput pins the OCR defect-5 fix as a regression:
// a provider that serialises empty arguments as the JSON literal null must not turn
// the default injection into a nil-map panic (which guardPanic would convert into a
// failed tool call for every parameterless invocation).
func TestF40InjectDefaultsSurvivesNullInput(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"limit": map[string]any{"type": "integer", "default": float64(20)},
			"q":     map[string]any{"type": "string"},
		},
	}
	got := string(injectDefaults(json.RawMessage(`null`), schema))
	if got != `{"limit":20}` {
		t.Fatalf("injectDefaults(null)=%s, want the default filled in", got)
	}

	// An explicit value must win over the default, and a non-object input must be
	// passed through untouched (the documented contract).
	if got := string(injectDefaults(json.RawMessage(`{"limit":5}`), schema)); got != `{"limit":5}` {
		t.Fatalf("explicit value was overwritten: %s", got)
	}
	if got := string(injectDefaults(json.RawMessage(`"str"`), schema)); got != `"str"` {
		t.Fatalf("non-object input was modified: %s", got)
	}
	// No defaults declared → byte-identical passthrough.
	bare := `{"x":1}`
	if got := string(injectDefaults(json.RawMessage(bare), map[string]any{"type": "object"})); got != bare {
		t.Fatalf("schema without defaults changed the input: %s", got)
	}
}

// TestF40ScalarDefaultsSkipsUnions documents the OCR medium finding (union/nullable
// "type" arrays are not collected). It is asserted as CURRENT behaviour, not as a
// desired one: the finding is real, but widening it changes which parameters the
// model silently receives a value for, so it needs a deliberate decision rather
// than a drive-by fix. If someone does widen it, this test fails and forces the
// change to be intentional.
func TestF40ScalarDefaultsSkipsUnions(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"scalar": map[string]any{"type": "string", "default": "a"},
			"union":  map[string]any{"type": []any{"string", "null"}, "default": "b"},
		},
	}
	defs := scalarDefaults(schema)
	if _, ok := defs["scalar"]; !ok {
		t.Fatalf("scalar default was not collected: %v", defs)
	}
	if _, ok := defs["union"]; ok {
		t.Fatalf("union-typed default is now collected — the OCR finding was fixed, update this test and the doc comment")
	}
}
