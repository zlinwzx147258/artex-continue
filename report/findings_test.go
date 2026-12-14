package report

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Autumn-27/artex/db"
)

// Chinese titles are 3 bytes per character, so a byte-wise cut lands inside a
// character roughly two thirds of the time and the .md name stops being valid
// UTF-8 (which is what a user then sees inside the exported zip).
func TestFindingFilenameTruncatesOnRuneBoundary(t *testing.T) {
	title := strings.Repeat("跨站脚本漏洞", 20) // 120 runes = 360 bytes
	for _, sev := range []string{"critical", "high", "medium", "low", "info", ""} {
		f := &db.DBFinding{ID: 123, Severity: sev, Name: title}
		name := FindingFilename(f)
		if !utf8.ValidString(name) {
			t.Fatalf("severity %q produced invalid UTF-8 filename: %q", sev, name)
		}
		if len(name) > findingFilenameBytes {
			t.Fatalf("severity %q filename is %d bytes, want <= %d: %q", sev, len(name), findingFilenameBytes, name)
		}
		if !strings.HasSuffix(name, ".md") || !strings.HasSuffix(strings.TrimSuffix(name, ".md"), "_#123") {
			t.Fatalf("severity %q lost its id/extension: %q", sev, name)
		}
		if strings.ContainsAny(name, `/\:*?"<>|`) {
			t.Fatalf("severity %q kept an unsafe filename character: %q", sev, name)
		}
	}
}

// Regression: the byte cut used to clip the id away from the end of the name.
func TestFindingFilenameKeepsIDAndExtension(t *testing.T) {
	f := &db.DBFinding{ID: 987654321, Severity: "high", Name: strings.Repeat("注入", 80)}
	name := FindingFilename(f)
	if want := "_#987654321.md"; !strings.HasSuffix(name, want) {
		t.Fatalf("name %q does not end with %q", name, want)
	}
	if len(name) > findingFilenameBytes {
		t.Fatalf("name is %d bytes, want <= %d", len(name), findingFilenameBytes)
	}
}

// Every cut point must stay on a boundary, including when the budget falls a
// single byte into a 3-byte character.
func TestTruncateFilenameBytesBoundaries(t *testing.T) {
	s := strings.Repeat("中", 10) // 30 bytes
	for max := 0; max <= len(s)+2; max++ {
		got := truncateFilenameBytes(s, max)
		if !utf8.ValidString(got) {
			t.Fatalf("max=%d produced invalid UTF-8: %q", max, got)
		}
		if len(got) > max {
			t.Fatalf("max=%d produced %d bytes: %q", max, len(got), got)
		}
	}
	if got := truncateFilenameBytes("abc", 10); got != "abc" {
		t.Fatalf("short input changed: %q", got)
	}
	if got := truncateFilenameBytes("abc", 0); got != "" {
		t.Fatalf("zero budget should yield empty, got %q", got)
	}
}

// A finding with no usable title must still produce a unique, safe name.
func TestFindingFilenameFallbacks(t *testing.T) {
	cases := []*db.DBFinding{
		{ID: 1},
		{ID: 2, Severity: "", Name: "", VulnClass: ""},
		{ID: 3, Name: "   "},
		{ID: 4, Name: "../../etc/passwd"},
	}
	seen := map[string]bool{}
	for i, f := range cases {
		name := FindingFilename(f)
		if !utf8.ValidString(name) || name == "" || strings.ContainsAny(name, `/\`) {
			t.Fatalf("case %d: bad filename %q", i, name)
		}
		if seen[name] {
			t.Fatalf("case %d: duplicate filename %q", i, name)
		}
		seen[name] = true
	}
	if got := FindingFilename(cases[1]); !strings.HasPrefix(got, "info_") || !strings.HasSuffix(got, fmt.Sprintf("_#%d.md", cases[1].ID)) {
		t.Fatalf("titleless fallback = %q", got)
	}
	// A name made only of unsafe characters must still produce a readable stem.
	if got := FindingFilename(&db.DBFinding{ID: 9, Name: "***"}); !strings.HasPrefix(got, "info_") || !strings.HasSuffix(got, "_#9.md") {
		t.Fatalf("punctuation-only title = %q", got)
	}
}
