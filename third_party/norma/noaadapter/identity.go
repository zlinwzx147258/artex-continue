// Package noaadapter wires the pure noa engine into Norma: it projects
// llm.Message into noa's flat representation and back, persists state and
// archives, and exposes the Compress tool.
//
// See docs/noa-实施方案.md for the specification.
package noaadapter

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"github.com/Autumn-27/norma/noa"
)

// fieldSep separates the seed's fields in its legacy (unambiguous) form.
const fieldSep = "|"

// DeriveMessageID computes a message's stable identity.
//
// llm.Message has no id field, so noa derives one from the content. A content
// hash rather than an array index is not a stylistic choice: indices shift
// whenever a message is pruned, a nudge is injected, or a session resumes, and
// every ref in the map would break at once. A hash stays put.
//
// text must already have any ref tag stripped. A tag inside the hash would make
// the id change every time the tag is re-rendered, which is every turn.
//
// The id must also be INJECTIVE: it is the key of State.MessageRefs.ByRaw, a
// map with one entry per id, so two messages sharing an id do not merely share
// a label — the later one overwrites the earlier entry and becomes permanently
// unaddressable. See identitySeed.
func DeriveMessageID(role noa.Role, ct noa.ContentType, text, toolCallID, toolName string) string {
	seed := identitySeed(string(role), string(ct), text, toolCallID, toolName)
	sum := sha256.Sum256([]byte(seed))
	return "h_" + hex.EncodeToString(sum[:])[:16]
}

// identitySeed builds the byte string the id hashes.
//
// F145 (R75 B3-3, confirmed by measurement): joining the fields with "|" is not
// injective, because the separator is also legal field content. ("a", "B|C") and
// ("a|B", "C") both hashed to h_b538cdd90e832aad. toolCallID and toolName reach
// here from the provider verbatim, so the collision is constructible, and the
// consequence is a lost ref, not a cosmetic clash.
//
// Where the legacy form is already unambiguous it is kept byte-for-byte, so ids
// for ordinary tool names and provider call ids do not move and no persisted
// state needs migrating. Only the four fields before text can absorb a
// separator; text is last and may contain anything.
func identitySeed(role, ct, text, toolCallID, toolName string) string {
	if !strings.ContainsAny(role+ct+toolCallID+toolName, fieldSep) {
		return role + fieldSep + ct + fieldSep + toolCallID + fieldSep + toolName + fieldSep + text
	}

	// Ambiguous case: length-prefix every field, so no field can absorb another
	// field's bytes and decoding is unique. The "v2:" tag keeps these seeds
	// disjoint from legacy-shaped ones by construction.
	var b strings.Builder
	b.WriteString("v2:")
	for _, f := range [5]string{role, ct, toolCallID, toolName, text} {
		b.WriteString(strconv.Itoa(len(f)))
		b.WriteByte(':')
		b.WriteString(f)
	}
	return b.String()
}

// ClusterCounter disambiguates messages that hash identically.
//
// Repeating a command produces byte-identical output, and two messages sharing
// an id would collapse into one in the ref map. The counter appends an
// occurrence suffix so each keeps its own identity, while the first occurrence
// keeps the bare hash — so an unchanged history projects to unchanged ids.
type ClusterCounter struct {
	counts map[string]int
}

// NewClusterCounter returns a counter for one projection pass. It must be fresh
// per pass: reusing one across passes would give the same message a different
// suffix each time.
func NewClusterCounter() *ClusterCounter {
	return &ClusterCounter{counts: map[string]int{}}
}

// Next returns the id to use for the next occurrence of base.
func (c *ClusterCounter) Next(base string) string {
	n := c.counts[base]
	c.counts[base] = n + 1
	if n == 0 {
		return base
	}
	return fmt.Sprintf("%s_%d", base, n)
}
