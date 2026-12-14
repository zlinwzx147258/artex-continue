package tool

// F242: sentinel restoration in the capped ripgrep path.
//
// The byte-transparency guarantee of the file cap depends on restoring ONLY the
// separator bytes rg printed in the line HEADER. Two defects broke that:
//
//  1. content mode searched \x1f before \x1e, so on a context line whose text
//     itself contained a \x1f the split landed inside the content: the path
//     swallowed the line number (poisoning the seen[path] cap key) and the \x1e
//     leaked through to the model;
//  2. with -n=false the line is "path<sep>content" — a single separator — but the
//     code rewrote two unconditionally, eating a genuine \x1f out of the content.
//
// These tests pin both, and pin the pure-ASCII path so the fix cannot regress the
// ordinary (byte-identical) case.

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// f242NeedRg skips unless a real rg is available; it never auto-installs.
func f242NeedRg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg not installed — skipping the ripgrep-backed path")
	}
	t.Setenv("NORMA_RIPGREP_NO_INSTALL", "1")
	os.Unsetenv("NORMA_DISABLE_RIPGREP")
}

func f242Write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// f242PlainRg runs rg with the same argv the tool uses EXCEPT the sentinel
// options, i.e. the bytes the tool is required to reproduce.
func f242PlainRg(t *testing.T, dir, pattern string, lineNums bool, before, after int) string {
	t.Helper()
	args := []string{"--color", "never", "--max-depth", "20", "--no-heading"}
	if lineNums {
		args = append(args, "-n")
	}
	if before > 0 {
		args = append(args, "-B", "1")
	}
	if after > 0 {
		args = append(args, "-A", "1")
	}
	args = append(args, "-e", pattern, "--", ".")
	cmd := exec.Command("rg", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 1 {
			t.Fatalf("plain rg: %v", err)
		}
	}
	return string(out)
}

// f242Capped drives the real capped path: maxFiles > 0 injects the sentinels.
func f242Capped(t *testing.T, dir, pattern string, lineNums bool, before, after, maxFiles int) string {
	t.Helper()
	res, ok := runWithRipgrep(context.Background(), "rg", ripgrepReq{
		pattern: pattern, mode: "content", showLines: lineNums,
		before: before, after: after, root: dir,
		maxDepth: 20, maxFiles: maxFiles,
	}, &ToolContext{WorkingDir: dir})
	if !ok {
		t.Fatal("runWithRipgrep reported failure")
	}
	return res.Flatten()
}

// Scenario 1/2/3 at the unit level: the exact strings rg emits, so the assertion
// targets the parsing bug itself rather than rg's file ordering.
func TestRgLinePathRestoresOnlyTheHeader(t *testing.T) {
	cases := []struct {
		name     string
		line     string
		lineNums bool
		wantPath string
		wantRest string
	}{
		{
			// Bug 1: context line whose content contains a \x1f. The separator is
			// the \x1e that appears first; the content \x1f must survive.
			name:     "context line with US in content",
			line:     ".\\t.txt\x1e1\x1epre \x1f here",
			lineNums: true,
			wantPath: ".\\t.txt",
			wantRest: ".\\t.txt-1-pre \x1f here",
		},
		{
			// Same, without line numbers (bug 1 + bug 2 shape).
			name:     "context line with US in content, no line numbers",
			line:     ".\\t.txt\x1epre \x1f here",
			lineNums: false,
			wantPath: ".\\t.txt",
			wantRest: ".\\t.txt-pre \x1f here",
		},
		{
			// Bug 2: one header separator only; the content \x1f is content.
			name:     "match line, no line numbers, US in content",
			line:     ".\\u.txt\x1fx then \x1f byte",
			lineNums: false,
			wantPath: ".\\u.txt",
			wantRest: ".\\u.txt:x then \x1f byte",
		},
		{
			// Scenario 2: match lines already worked; keep them working.
			name:     "match line with US in content",
			line:     ".\\t.txt\x1f2\x1fpre \x1f here",
			lineNums: true,
			wantPath: ".\\t.txt",
			wantRest: ".\\t.txt:2:pre \x1f here",
		},
		{
			name:     "match line whose content contains RS",
			line:     ".\\t.txt\x1f2\x1fa \x1e b",
			lineNums: true,
			wantPath: ".\\t.txt",
			wantRest: ".\\t.txt:2:a \x1e b",
		},
		{
			name:     "plain line, sentinel free",
			line:     ".\\d.txt\x1f1\x1fplain match line here",
			lineNums: true,
			wantPath: ".\\d.txt",
			wantRest: ".\\d.txt:1:plain match line here",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path, restored, track := rgLinePath(c.line, "content", c.lineNums)
			if !track {
				t.Fatalf("track=false, want a tracked line")
			}
			if path != c.wantPath {
				t.Errorf("path = %q, want %q", path, c.wantPath)
			}
			if restored != c.wantRest {
				t.Errorf("restored = %q, want %q", restored, c.wantRest)
			}
		})
	}
}

// Scenario 1+2+3 end to end: real rg, sentinel bytes inside the file content.
// The capped output must equal what plain rg would have printed.
func TestCappedRipgrepRestoresSentinelContent(t *testing.T) {
	f242NeedRg(t)
	dir := t.TempDir()
	f242Write(t, dir, map[string]string{
		"t.txt": "pre \x1f here\nmatch here\npost \x1f tail\n",
		"d.txt": "plain match line here\n",
	})

	for _, lineNums := range []bool{true, false} {
		got := f242Capped(t, dir, "match", lineNums, 1, 1, 60)
		if strings.Contains(got, "\x1e") {
			t.Errorf("lineNums=%v: RS sentinel leaked to the model: %q", lineNums, got)
		}
		if !strings.Contains(got, "pre \x1f here") || !strings.Contains(got, "post \x1f tail") {
			t.Errorf("lineNums=%v: content sentinels were rewritten: %q", lineNums, got)
		}
		for _, ln := range strings.Split(strings.TrimRight(got, "\n"), "\n") {
			if ln == "--" {
				continue
			}
			if !strings.HasPrefix(ln, ".\\t.txt") && !strings.HasPrefix(ln, ".\\d.txt") {
				t.Errorf("lineNums=%v: line does not start at a real path: %q", lineNums, ln)
			}
		}
		// The two-file tree makes rg's walk order non-deterministic, so compare the
		// bytes line by line with order factored out — the point here is the
		// restored bytes, not which file rg reached first.
		want := f242PlainRg(t, dir, "match", lineNums, 1, 1)
		if f242SortedLines(got) != f242SortedLines(want) {
			t.Errorf("lineNums=%v: capped output differs from plain rg\n got=%q\nwant=%q",
				lineNums, got, want)
		}
	}
}

// Scenario 4: the ordinary case must stay byte-identical. This is the guard that
// matters most — the fix must not disturb content that carries no sentinels.
//
// Two comparisons are needed because rg's directory walk is not ordered: a single
// file gives a deterministic stream, so the whole output can be compared by
// sha256; several files do not, so their lines are sorted first and the sorted
// bytes are hashed. Same bytes either way, order excluded.
func TestCappedRipgrepAsciiIdentical(t *testing.T) {
	f242NeedRg(t)

	// Single file: byte-for-byte, whole stream.
	one := t.TempDir()
	f242Write(t, one, map[string]string{"a.txt": "alpha\nmatch one\nomega\n"})
	for _, lineNums := range []bool{true, false} {
		for _, ctx := range []struct{ b, a int }{{0, 0}, {1, 1}} {
			got := f242Capped(t, one, "match", lineNums, ctx.b, ctx.a, 60)
			want := f242PlainRg(t, one, "match", lineNums, ctx.b, ctx.a)
			gh := sha256.Sum256([]byte(got))
			wh := sha256.Sum256([]byte(want))
			if gh != wh {
				t.Fatalf("single file, lineNums=%v ctx=%d/%d: sha256 differs\n got=%x %q\nwant=%x %q",
					lineNums, ctx.b, ctx.a, gh, got, wh, want)
			}
		}
	}

	// Several files: identical bytes, order-insensitive.
	many := t.TempDir()
	f242Write(t, many, map[string]string{
		"a.txt": "alpha\nmatch one\nomega\n",
		"b.txt": "beta\nmatch two\n",
		"c.txt": "gamma delta\n",
	})
	for _, lineNums := range []bool{true, false} {
		for _, ctx := range []struct{ b, a int }{{0, 0}, {1, 1}} {
			got := f242Capped(t, many, "match", lineNums, ctx.b, ctx.a, 60)
			want := f242PlainRg(t, many, "match", lineNums, ctx.b, ctx.a)
			gh := sha256.Sum256([]byte(f242SortedLines(got)))
			wh := sha256.Sum256([]byte(f242SortedLines(want)))
			if gh != wh {
				t.Fatalf("multi file, lineNums=%v ctx=%d/%d: sorted sha256 differs\n got=%x %q\nwant=%x %q",
					lineNums, ctx.b, ctx.a, gh, got, wh, want)
			}
		}
	}
}

// f242SortedLines returns the newline-terminated lines in sorted order, keeping
// every byte of each line intact.
func f242SortedLines(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	sort.Strings(lines)
	return strings.Join(lines, "\n") + "\n"
}

// Scenario 5: the cap still truncates, and the notice still appears.
func TestCappedRipgrepStillTruncates(t *testing.T) {
	f242NeedRg(t)
	dir := t.TempDir()
	f242Write(t, dir, map[string]string{
		"a.txt": "match a\n", "b.txt": "match b\n", "c.txt": "match c\n",
	})
	got := f242Capped(t, dir, "match", true, 0, 0, 2)
	if !strings.Contains(got, "file cap of 2 files") {
		t.Errorf("missing cap notice: %q", got)
	}
	// Count distinct paths surviving, by cutting each line at its first header
	// separator (line numbers are on, so the header is "path<sep><line><sep>...").
	seen := map[string]bool{}
	for _, ln := range strings.Split(strings.TrimRight(got, "\n"), "\n") {
		if ln == "--" || strings.HasPrefix(ln, "[Grep") {
			continue
		}
		if i := strings.Index(ln, "\x1f"); i >= 0 {
			ln = ln[:i]
		}
		seen[ln] = true
	}
	if len(seen) != 2 {
		t.Errorf("kept %d files, want 2: %v (%q)", len(seen), seen, got)
	}
}

// Scenario 6: maxFiles==0 leaves rg's argv untouched, so the output is plain rg
// output and content sentinels are never rewritten — they were never introduced.
// (--max-depth is unrelated and is still injected.)
func TestUncappedRipgrepLeavesContentAlone(t *testing.T) {
	f242NeedRg(t)
	dir := t.TempDir()
	f242Write(t, dir, map[string]string{"u.txt": "x then \x1f byte\n"})

	for _, lineNums := range []bool{true, false} {
		got := f242Capped(t, dir, "then", lineNums, 0, 0, 0)
		want := f242PlainRg(t, dir, "then", lineNums, 0, 0)
		if got != want {
			t.Errorf("lineNums=%v: maxFiles=0 is not the untouched path\n got=%q\nwant=%q",
				lineNums, got, want)
		}
		if !strings.Contains(got, "x then \x1f byte") {
			t.Errorf("lineNums=%v: content bytes changed: %q", lineNums, got)
		}
	}
}
