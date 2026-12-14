package tool

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// R75 probe — alreadyCaptured treats the generic truncation notice as proof that
// Capture already ran. But webfetch/websearch call truncate(s, 50000) directly, so
// their output carries the same notice while never having been sized against the
// session cap (default 30000, possibly far lower). CaptureOnce then hands it back
// untouched and the global net the comment describes does nothing.
func TestR75CaptureOnceCapsDirectlyTruncatedOutput(t *testing.T) {
	tc := &ToolContext{MaxOutputChars: 30000}
	// What webfetch/websearch produce: truncate() with their own 50000 budget.
	big := strings.Repeat("a", 60000)
	direct := truncate(big, 50000)
	if len(direct) <= tc.MaxOutputChars {
		t.Fatalf("fixture is not oversized: %d", len(direct))
	}
	if alreadyCaptured(direct) {
		t.Log("NOTE: alreadyCaptured() reports true for directly-truncated output")
	}
	got := CaptureOnce(tc, direct)
	t.Logf("input %d bytes -> CaptureOnce %d bytes (cap %d)", len(direct), len(got), tc.MaxOutputChars)
	if len(got) > tc.MaxOutputChars*2 {
		t.Errorf("RED: CaptureOnce returned %d bytes for a %d-byte budget — "+
			"the generic truncation notice is being taken as proof of Capture, so the cap is bypassed",
			len(got), tc.MaxOutputChars)
		return
	}
	t.Log("GREEN: the global cap still applies to directly-truncated output")
}

// R75 probe — truncate cuts on a byte index, so a multi-byte rune at the cut is
// split and the result is invalid UTF-8. The repo is strict about this (PG text
// columns and the JSON writer both reject or mangle invalid bytes).
func TestR75TruncateIsUTF8Safe(t *testing.T) {
	// 3-byte runes; half of max will land mid-rune for a suitable max.
	s := strings.Repeat("中", 2000)
	out := truncate(s, 1001)
	if !utf8.ValidString(out) {
		t.Errorf("RED: truncate produced invalid UTF-8 (len=%d) — the cut is byte-based, not rune-based",
			len(out))
		return
	}
	t.Log("GREEN: truncate output is valid UTF-8")
}

// R75 probe — the persisted-output pointer used !HasPrefix(rel, "..") to decide
// "is this inside the working dir?". That rejects legitimate INSIDE paths whose
// name merely starts with "..", e.g. a sibling directory "..cache": the pointer
// then falls back to an absolute host path instead of the relative one. (ocr
// reported this line with the direction reversed — as "too wide, emits a bad
// relative path" — but the code errs the other way: it is too narrow.)
func TestR75CapturePointerUsesRelativeForDotDotPrefixName(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, "work")
	out := filepath.Join(work, "..cache") // INSIDE work, name starts with ".."
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	tc := &ToolContext{MaxOutputChars: 100, OutputDir: out, WorkingDir: work}
	got := Capture(tc, strings.Repeat("x", 500))
	ptr := got[strings.Index(got, "<persisted-output>"):]
	t.Logf("pointer: %s", firstLineOf(ptr))
	if strings.Contains(ptr, work) {
		t.Errorf("RED: pointer fell back to the absolute host path %q although the file "+
			"is inside the working dir — the ..-prefix check is too narrow", work)
		return
	}
	t.Log("GREEN: inside path expressed relative to the working dir")
}

// The genuinely-outside case must still stay absolute.
func TestR75CapturePointerKeepsAbsoluteWhenOutside(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, "work")
	out := filepath.Join(dir, "elsewhere")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	tc := &ToolContext{MaxOutputChars: 100, OutputDir: out, WorkingDir: work}
	got := Capture(tc, strings.Repeat("x", 500))
	if !strings.Contains(got, out) {
		t.Errorf("a file outside the working dir must keep its absolute pointer, got: %s", firstLineOf(got))
	}
	t.Log("GREEN: outside path kept absolute")
}

// R75 probe — MultiEdit accepts an empty old_string. strings.Count(content, "")
// is len+1 and ReplaceAll(content, "", new) inserts new_string between EVERY
// character, so the write explodes the file.
func TestR75MultiEditRejectsEmptyOldString(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(p, []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}
	tc := &ToolContext{WorkingDir: dir}
	res, err := runMultiEdit(context.Background(), json.RawMessage(
		`{"file_path":"f.txt","edits":[{"old_string":"","new_string":"XX","replace_all":true}]}`), tc)
	if err != nil {
		t.Fatalf("go error: %v", err)
	}
	after, _ := os.ReadFile(p)
	t.Logf("result=%q file=%q", firstLineOf(res.Flatten()), string(after))
	if !res.IsError {
		t.Errorf("RED: an empty old_string was accepted (file became %q) — "+
			"Count() reports len+1 matches and ReplaceAll inserts between characters", string(after))
		return
	}
	t.Log("GREEN: empty old_string rejected")
}

// R75 probe — the same hole in Edit.
func TestR75EditRejectsEmptyOldString(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(p, []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}
	spec := NewEdit()
	res, err := spec.Call(context.Background(), json.RawMessage(
		`{"file_path":"f.txt","old_string":"","new_string":"XX","replace_all":true}`),
		&ToolContext{WorkingDir: dir})
	if err != nil {
		t.Fatalf("go error: %v", err)
	}
	after, _ := os.ReadFile(p)
	t.Logf("result=%q file=%q", firstLineOf(res.Flatten()), string(after))
	if !res.IsError {
		t.Errorf("RED: Edit accepted an empty old_string (file became %q)", string(after))
		return
	}
	t.Log("GREEN: Edit rejects empty old_string")
}

// R75 probe — TodoWrite stores any status string. The schema's enum is advisory
// only: ValidateInput has no enum branch, so "done" is persisted verbatim and
// later rendered back to the model as [done].
func TestR75TodoWriteRejectsUnknownStatus(t *testing.T) {
	st := NewTodoStore()
	tl := st.Tool()
	res, err := tl.Call(context.Background(), json.RawMessage(
		`{"todos":[{"content":"x","status":"done"}]}`), nil)
	if err != nil {
		t.Fatalf("go error: %v", err)
	}
	got := st.List()
	t.Logf("result=%q stored=%+v", firstLineOf(res.Flatten()), got)
	if len(got) > 0 && got[0].Status == "done" {
		t.Errorf("RED: unknown status %q was persisted and will be re-rendered to the model", got[0].Status)
		return
	}
	t.Log("GREEN: unknown status rejected")
}

func firstLineOf(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i] + "…"
	}
	return s
}
