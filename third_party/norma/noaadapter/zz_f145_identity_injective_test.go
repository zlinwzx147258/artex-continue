package noaadapter

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/noa"
)

// F145 — DeriveMessageID must be injective over its inputs.
//
// The identity is the key of State.MessageRefs.ByRaw, which is persisted to
// state.json and re-loaded on resume. Two messages that map to one key do not
// merely share a label: Project overwrites sc.Origins and Project's caller
// overwrites ByRaw, so one of them becomes permanently unaddressable while the
// survivor's ref is recorded under an id that also claims the other's content.

// R75 confirmed this pair by measurement; the ids must never be equal again.
func TestF145SeedCollisionIsFixed(t *testing.T) {
	a := DeriveMessageID(noa.RoleAssistant, noa.CTToolResult, "X", "a", "B|C")
	b := DeriveMessageID(noa.RoleAssistant, noa.CTToolResult, "X", "a|B", "C")
	t.Logf("(toolCallID=a,   toolName=B|C) -> %s", a)
	t.Logf("(toolCallID=a|B, toolName=C  ) -> %s", b)
	if a == b {
		t.Fatalf("two distinct (toolCallID, toolName) pairs still share id %s", a)
	}
}

// The general property: any single-field difference must change the id, for
// every separator the old "|" scheme conflated and for a delimiter-bearing
// field. This is exhaustive over a small adversarial field alphabet, not a
// sample: 6 inputs per slot, all pairs compared.
func TestF145DeriveMessageIDIsInjective(t *testing.T) {
	roles := []noa.Role{noa.RoleUser, noa.RoleAssistant, noa.RoleTool}
	cts := []noa.ContentType{noa.CTText, noa.CTToolCall, noa.CTToolResult, noa.CTReasoning}
	// Adversarial values: every separator the legacy scheme used, the NUL/US
	// bytes a candidate fix might introduce, plus empty.
	fields := []string{"", "a", "b", "|", "a|b", "|a", "a|", "\x00", "a\x00b", "\x1f", "a\x1fb"}

	type key struct{ role, ct, tcid, tn, text string }
	seen := map[string]key{}
	n := 0
	for _, r := range roles {
		for _, ct := range cts {
			for _, tcid := range fields {
				for _, tn := range fields {
					for _, text := range fields {
						id := DeriveMessageID(r, ct, text, tcid, tn)
						k := key{string(r), string(ct), tcid, tn, text}
						n++
						if prev, dup := seen[id]; dup {
							t.Fatalf("INJECTIVITY VIOLATED: %s\n  got      %+v\n  collides with %+v", id, k, prev)
						}
						seen[id] = k
					}
				}
			}
		}
	}
	t.Logf("checked %d distinct input tuples, all ids distinct", n)
}

// legacyDeriveMessageID is the pre-F145 algorithm, reproduced here so the harm
// it caused stays documented and independently checkable rather than living
// only in a git diff.
func legacyDeriveMessageID(role noa.Role, ct noa.ContentType, text, toolCallID, toolName string) string {
	seed := string(role) + "|" + string(ct) + "|" + toolCallID + "|" + toolName + "|" + text
	sum := sha256.Sum256([]byte(seed))
	return "h_" + hex.EncodeToString(sum[:])[:16]
}

// The harm path: an id collision is not a cosmetic clash. ByRaw holds one entry
// per id, so the losing message gets no ref at all and can never be addressed,
// while the winner's entry is written under an id that also claims the other's
// content. This is why the injectivity property above is load-bearing.
func TestF145LegacySeedCollisionLosesAMessage(t *testing.T) {
	pairs := [][2]string{{"a", "B|C"}, {"a|B", "C"}}
	var legacy, fixed []noa.CoreMessage
	for _, p := range pairs {
		legacy = append(legacy, noa.CoreMessage{
			ID:   legacyDeriveMessageID(noa.RoleAssistant, noa.CTToolResult, "X", p[0], p[1]),
			Role: noa.RoleAssistant, ContentType: noa.CTToolResult,
			ToolCallID: p[0], ToolName: p[1], Text: "X",
		})
		fixed = append(fixed, noa.CoreMessage{
			ID:   DeriveMessageID(noa.RoleAssistant, noa.CTToolResult, "X", p[0], p[1]),
			Role: noa.RoleAssistant, ContentType: noa.CTToolResult,
			ToolCallID: p[0], ToolName: p[1], Text: "X",
		})
	}

	lres := noa.AssignRefs(legacy, noa.AssignRefsOptions{NextIndex: 1})
	if len(lres.Map.ByRef) != 1 {
		t.Fatalf("expected the legacy ids to collapse 2 messages into 1 ref, got %d", len(lres.Map.ByRef))
	}
	t.Logf("LEGACY: %d distinct messages -> %d ref(s) %v — one is unaddressable",
		len(legacy), len(lres.Map.ByRef), lres.Map.ByRef)

	fres := noa.AssignRefs(fixed, noa.AssignRefsOptions{NextIndex: 1})
	if len(fres.Map.ByRef) != 2 {
		t.Fatalf("FIXED ids still collapse: 2 messages -> %d ref(s) %v", len(fres.Map.ByRef), fres.Map.ByRef)
	}
}

// Compatibility: the new scheme must reproduce the legacy id byte-for-byte
// whenever the legacy seed was already unambiguous. These four ids were
// computed by an independent Go program from the legacy formula, not copied
// from this package, so they are a real cross-check rather than a tautology.
//
// This is what makes the fix migration-free: noa is off by default, and for
// every tool name and provider call id in ordinary use — those without a "|" —
// ids simply do not move.
func TestF145LegacyIdsUnchangedForOrdinaryInputs(t *testing.T) {
	cases := []struct {
		role           noa.Role
		ct             noa.ContentType
		text, tcid, tn string
		want           string
	}{
		{noa.RoleAssistant, noa.CTToolCall, `{"command":"ls"}`, "c1", "Bash", "h_e0c7f9d1ef7f8d1a"},
		{noa.RoleUser, noa.CTText, "hello world", "", "", "h_0dbba87f6ff5af43"},
		{noa.RoleAssistant, noa.CTReasoning, "thinking...", "", "", "h_4f3b22579fc1b01f"},
		{noa.RoleTool, noa.CTToolResult, "file body", "c1", "Read", "h_9cbaf63493f128b8"},
		// Tool result as the projection actually builds it: name recovered from
		// the call, text stripped of any ref tag.
		{noa.RoleTool, noa.CTToolResult, "output", "toolu_01ABC", "mcp__browser__navigate", "h_b15497a2180dbb80"},
	}
	for _, c := range cases {
		got := DeriveMessageID(c.role, c.ct, c.text, c.tcid, c.tn)
		if got != c.want {
			t.Errorf("id moved for ordinary input (%s,%s,%q,%q): got %s, want %s (legacy %s)",
				c.role, c.ct, c.tcid, c.tn, got, c.want, legacyDeriveMessageID(c.role, c.ct, c.text, c.tcid, c.tn))
			continue
		}
		if legacy := legacyDeriveMessageID(c.role, c.ct, c.text, c.tcid, c.tn); legacy != got {
			t.Errorf("golden %s does not match legacy formula %s", got, legacy)
		}
	}
}

// The compact boundary is deliberate. With the whole history in view the two
// colliding cores land in DIFFERENT host messages, and Project's run-grouping in
// Reassemble happens to keep them apart — so the bug is invisible. A compaction
// boundary (a resume after the built-in compactor ran, which is the normal shape
// of a long session) slices history at a point that puts both colliding cores in
// ONE host message, where the collapse becomes visible.
func TestF145ProjectionKeepsBothMessagesAddressable(t *testing.T) {
	// Sanity: with the whole history in view the pair stays separated, which is
	// why this defect survived — the two cores never share a host message here.
	cores, sc := Project(collidingHostMessages())
	if len(sc.Origins) != len(cores) {
		t.Fatalf("full-history sidecar holds %d origins for %d cores", len(sc.Origins), len(cores))
	}
	if n := countDistinctRefs(cores); n != len(cores) {
		t.Fatalf("full-history projection collapses: %d cores -> %d refs", len(cores), n)
	}

	// Both tool_results in ONE host message, with the tool_use blocks that name
	// their calls in view, so both names resolve and the legacy seed matches.
	grouped := []llm.Message{
		boundaryMessage(),
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: "a", Name: "B|C", Input: []byte(`{}`)},
		}},
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: "a|B", Name: "C", Input: []byte(`{}`)},
		}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ToolResultText("a", "SAME", false),
			llm.ToolResultText("a|B", "SAME", false),
		}},
	}
	gcores, gsc := Project(grouped)
	if len(gcores) != 4 {
		t.Fatalf("expected 4 cores behind the boundary, got %d", len(gcores))
	}
	if len(gsc.Origins) != len(gcores) {
		t.Fatalf("SIDECAR COLLAPSE: %d cores but only %d origins — a ref was overwritten", len(gcores), len(gsc.Origins))
	}
	if n := countDistinctRefs(gcores); n != len(gcores) {
		t.Fatalf("PROJECTION COLLAPSE: %d cores -> %d ref(s): one message is unaddressable", len(gcores), n)
	}
}

// boundaryMessage is a stand-in for the built-in compactor's marker: Project
// slices history at the last one, so everything after it is one session view.
func boundaryMessage() llm.Message {
	return llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockCompactBoundary}}}
}

func countDistinctRefs(cores []noa.CoreMessage) int {
	res := noa.AssignRefs(cores, noa.AssignRefsOptions{NextIndex: 1})
	return len(res.Map.ByRef)
}

// collidingHostMessages is the R75 pair expressed as host history: one tool
// call named "B|C" whose result is "C", and another named "C" whose result is
// "B|C". Their tool_result cores hit the same seed, so the id must differ.
func collidingHostMessages() []llm.Message {
	return []llm.Message{
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: "a", Name: "B|C", Input: []byte(`{}`)},
		}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ToolResultText("a", "C", false),
		}},
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: "a|B", Name: "C", Input: []byte(`{}`)},
		}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ToolResultText("a|B", "B|C", false),
		}},
	}
}

func TestF145ClusterCounterStillSeparatesRepeats(t *testing.T) {
	cc := NewClusterCounter()
	base := DeriveMessageID(noa.RoleTool, noa.CTToolResult, "out", "call_1", "Read")
	first, second := cc.Next(base), cc.Next(base)
	if first == second {
		t.Fatalf("identical repeats share id %s", first)
	}
	if first != base {
		t.Fatalf("first occurrence changed: %s != %s", first, base)
	}
	if want := fmt.Sprintf("%s_1", base); second != want {
		t.Fatalf("second occurrence = %s, want %s", second, want)
	}
}

// TestF145TheIDIsPersistedToStateJSON settles the migration question by
// measurement rather than by reading: the id is the key of MessageRefs.ByRaw,
// which StateStore writes to <session>/state.json and re-loads on resume. Any
// change to the derivation therefore has to be judged against old state files.
//
// It also pins the reason the F145 fix is migration-free: this test asserts the
// id survives a save/load round trip, and
// TestF145LegacyIdsUnchangedForOrdinaryInputs asserts the id does not move for
// inputs without a "|".
func TestF145TheIDIsPersistedToStateJSON(t *testing.T) {
	dir := t.TempDir()
	cores, _ := Project(collidingHostMessages())
	res := noa.AssignRefs(cores, noa.AssignRefsOptions{NextIndex: 1})

	st := noa.CreateInitialState("f145", dir)
	st.MessageRefs = res.Map
	st.Blocks = append(st.Blocks, noa.CompressionBlock{
		BlockID: "b1", Tier: 1, Summary: "s",
		DirectMessageIDs: []string{cores[1].ID}, EffectiveMessageIDs: []string{cores[1].ID},
		StartRef: "m00001", EndRef: "m00001", Active: true,
	})

	store := NewStateStore(dir)
	if err := store.Save(st); err != nil {
		t.Fatalf("save: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	if !strings.Contains(string(raw), cores[1].ID) {
		t.Fatalf("derived id %s is NOT in state.json; persistence assumption is wrong", cores[1].ID)
	}
	// And it is the ByRaw KEY, i.e. the durable link between a ref and a message.
	if !strings.Contains(string(raw), `"byRaw"`) {
		t.Fatal("state.json has no byRaw map")
	}
	t.Logf("CONFIRMED PERSISTED: id %s is a byRaw key in state.json", cores[1].ID)

	// Reload and confirm the ref still resolves to the same raw id.
	back, err := NewStateStore(dir).Load("f145", dir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got, ok := noa.RawForRef(back.MessageRefs, res.Map.ByRaw[cores[1].ID]); !ok || got != cores[1].ID {
		t.Fatalf("round trip lost the mapping: got %q ok=%v, want %q", got, ok, cores[1].ID)
	}
}

// f145Alphabet is the adversarial alphabet: the legacy separator, the bytes a
// naive "use a control char instead" fix would introduce, and digits/colons that
// a length-prefix encoding must not confuse with field boundaries.
const f145Alphabet = "ab|:\x00\x1f019"

// randomField builds a short random string over f145Alphabet.
func randomField(r *rand.Rand, maxLen int) string {
	n := r.Intn(maxLen + 1)
	b := make([]byte, n)
	for i := range b {
		b[i] = f145Alphabet[r.Intn(len(f145Alphabet))]
	}
	return string(b)
}

// The property, checked on random inputs over the adversarial alphabet rather
// than a hand-picked pair. Deterministic seed, so a failure reproduces.
func TestF145InjectiveOnRandomInputs(t *testing.T) {
	r := rand.New(rand.NewSource(0xF145))
	roles := []noa.Role{noa.RoleUser, noa.RoleAssistant, noa.RoleTool}
	cts := []noa.ContentType{noa.CTText, noa.CTToolCall, noa.CTToolResult, noa.CTReasoning}

	type key struct{ role, ct, tcid, tn, text string }
	seen := map[string]key{}
	for i := 0; i < 200000; i++ {
		k := key{
			string(roles[r.Intn(len(roles))]),
			string(cts[r.Intn(len(cts))]),
			randomField(r, 4), randomField(r, 4), randomField(r, 4),
		}
		id := DeriveMessageID(noa.Role(k.role), noa.ContentType(k.ct), k.text, k.tcid, k.tn)
		// Injectivity is "equal ids IMPLY equal inputs"; a repeated tuple is
		// expected to repeat its id, so only a differing tuple is a violation.
		if prev, dup := seen[id]; dup && prev != k {
			t.Fatalf("INJECTIVITY VIOLATED on random input: %s\n  got %+v\n  collides with %+v", id, k, prev)
		}
		seen[id] = k
	}
	t.Logf("200000 random tuples, %d distinct ids — no collisions", len(seen))
}

// Native fuzz target: `go test ./noaadapter/ -run x -fuzz FuzzF145DeriveMessageIDInjective`.
// Two independent field tuples are derived from one input; their ids must differ
// whenever the tuples differ.
func FuzzF145DeriveMessageIDInjective(f *testing.F) {
	for _, s := range []string{"a|b", "|", "\x00", "a\x00b", "", "a:b", "019|"} {
		f.Add(s, s, s, s, s)
	}
	f.Fuzz(func(t *testing.T, a, b, c, d, e string) {
		roles := []noa.Role{noa.RoleUser, noa.RoleAssistant, noa.RoleTool}
		cts := []noa.ContentType{noa.CTText, noa.CTToolCall, noa.CTToolResult, noa.CTReasoning}
		seen := map[string][2]string{}
		for _, role := range roles {
			for _, ct := range cts {
				id := DeriveMessageID(role, ct, a, b, c)
				k := [2]string{string(role) + "|" + string(ct), b + "\x00" + c}
				if prev, dup := seen[id]; dup {
					t.Fatalf("collision: %q\n  %v\n  %v", id, k, prev)
				}
				seen[id] = k
				// The other three slots must each move the id on their own.
				for _, alt := range []struct {
					name string
					id   string
				}{
					{"text", DeriveMessageID(role, ct, d, b, c)},
					{"toolCallID", DeriveMessageID(role, ct, a, e, c)},
					{"toolName", DeriveMessageID(role, ct, a, b, e)},
				} {
					if alt.name == "text" && d == a {
						continue
					}
					if alt.name == "toolCallID" && e == b {
						continue
					}
					if alt.name == "toolName" && e == c {
						continue
					}
					if alt.id == id {
						t.Fatalf("%s change did not move id %q (a=%q b=%q c=%q d=%q e=%q)",
							alt.name, id, a, b, c, d, e)
					}
				}
			}
		}
	})
}

// ordinaryHistory is a resume-shaped history with no "|" in any call id or tool
// name — i.e. every id the legacy algorithm produced for it.
func ordinaryHistory() []llm.Message {
	return []llm.Message{
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: "call_1", Name: "Bash", Input: []byte(`{"command":"ls"}`)},
		}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText("call_1", "a.txt", false)}},
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: "call_2", Name: "Read", Input: []byte(`{"file_path":"a.txt"}`)},
		}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText("call_2", "body", false)}},
	}
}

// MIGRATION QUESTION, answered: a state.json written by the legacy algorithm is
// still fully usable, because for these inputs the new derivation reproduces the
// legacy ids exactly. The refs a resumed session had already shown the model
// keep resolving, so no startup recompute and no migration step is required.
func TestF145LegacyStateJSONStillResolvesAfterFix(t *testing.T) {
	dir := t.TempDir()

	// Write a state file the way the OLD algorithm would have: legacy ids.
	legacy := noa.MessageRefMap{ByRaw: map[string]string{}, ByRef: map[string]string{}}
	cores, _ := Project(ordinaryHistory())
	for i, c := range cores {
		legacyID := legacyDeriveMessageID(c.Role, c.ContentType, c.Text, c.ToolCallID, c.ToolName)
		ref := fmt.Sprintf("m%05d", i+1)
		legacy.ByRaw[legacyID] = ref
		legacy.ByRef[ref] = legacyID
	}
	st := noa.CreateInitialState("resume", dir)
	st.MessageRefs = legacy
	if err := NewStateStore(dir).Save(st); err != nil {
		t.Fatalf("save legacy state: %v", err)
	}

	back, err := NewStateStore(dir).Load("resume", dir)
	if err != nil {
		t.Fatalf("load legacy state: %v", err)
	}

	// Re-project the SAME history with the NEW derivation.
	fresh, _ := Project(ordinaryHistory())
	missing := 0
	for _, c := range fresh {
		if _, ok := back.MessageRefs.ByRaw[c.ID]; !ok {
			missing++
			t.Errorf("legacy state does not resolve new id %s — this id MOVED, migration needed", c.ID)
		}
	}
	if missing > 0 {
		t.Fatalf("%d/%d ids moved across the fix", missing, len(fresh))
	}
	t.Logf("COMPATIBLE: all %d ids reproduced byte-for-byte; legacy state.json needs no migration", len(fresh))
}

// The one case that does not reproduce: an id that was the WINNER of a legacy
// collision. It cannot be reproduced by any correct algorithm, so the resumed
// session must degrade gracefully — allocate a fresh ref — rather than crash or
// hand the model a ref that resolves to the wrong message.
func TestF145LegacyCollisionWinnerRefDegradesGracefully(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ARTEX_PG_DSN", "") // no host dependency in this path

	legacyID := legacyDeriveMessageID(noa.RoleAssistant, noa.CTToolResult, "X", "a", "B|C")
	st := noa.CreateInitialState("resume", dir)
	st.MessageRefs = noa.MessageRefMap{
		ByRaw: map[string]string{legacyID: "m00001"},
		ByRef: map[string]string{"m00001": legacyID},
	}
	if err := NewStateStore(dir).Save(st); err != nil {
		t.Fatalf("save: %v", err)
	}
	back, err := NewStateStore(dir).Load("resume", dir)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	// The stale entry is present but no live message carries that id any more.
	cores, _ := Project(collidingHostMessages())
	for _, c := range cores {
		if c.ID == legacyID {
			t.Fatalf("a correct algorithm must not reproduce the ambiguous id %s", legacyID)
		}
	}

	// AssignRefs extends the map; the stale ref is untouched and the live
	// messages get fresh refs. Nothing panics and nothing is mis-addressed.
	res := noa.AssignRefs(cores, noa.AssignRefsOptions{
		Existing:  back.MessageRefs,
		NextIndex: noa.HighestUsedIndex(back.MessageRefs) + 1,
	})
	for _, c := range cores {
		ref, ok := res.Map.ByRaw[c.ID]
		if !ok || ref == noa.BlockedRef {
			t.Fatalf("core %s got no usable ref", c.ID)
		}
	}
	if got, ok := res.Map.ByRef["m00001"]; !ok || got != legacyID {
		t.Fatalf("stale entry was disturbed: %q ok=%v", got, ok)
	}
	t.Logf("GRACEFUL: stale legacy ref m00001 left alone; %d live messages got fresh refs", len(cores))
}
