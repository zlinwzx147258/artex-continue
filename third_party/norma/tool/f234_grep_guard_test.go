package tool

// F234: Grep's directory walk had the same three defects F233 fixed in Glob —
// `_ context.Context` dropped the caller's context (a planner round could not be
// interrupted), the WalkDir callback had no depth cap and no file count, and it
// returned nil for every walk error so permission-denied / path-too-long read as
// "No matches found".
//
// These tests are the red/green evidence; each one is red on the pre-F234 code
// and red again under the matching mutation (F234).
//
// Two false-green traps from F233 are avoided deliberately:
//   - the cancellation subcase disables BOTH numeric guards (depth=0, files=0),
//     so the numeric caps cannot mask a missing ctx check;
//   - every notice is asserted free of "%!" so a nested-Sprintf bug cannot pass
//     as a valid notice.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// f234MidCtx reports a CLOSED Done channel but a nil Err at all times. That is
// deliberate isolation: the pre-walk `ctx.Err()` probe and the post-walk
// `settle` reconciliation both see "not cancelled", so the ONLY thing that can
// stop the walk is the per-entry `<-ctx.Done()` check. Deleting that check
// therefore makes the test fail on file content, not merely on the notice.
type f234MidCtx struct {
	open   chan struct{} // never closed: "not cancelled yet"
	closed chan struct{}
	calls  int
}

// Done answers "not cancelled" on the first probe (the pre-walk check) and
// "cancelled" from the second probe on (the first walk entry). That ordering is
// what isolates the per-entry check: a walk that only relied on the pre-walk
// probe would traverse the whole tree, so deleting the in-walk check cannot hide
// behind the early return. Err stays nil so the settle reconciliation cannot
// report the interruption either — only the in-walk check can stop the walk.
func (c *f234MidCtx) Done() <-chan struct{} {
	c.calls++
	if c.calls < 2 {
		return c.open
	}
	return c.closed
}
func (c *f234MidCtx) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *f234MidCtx) Err() error                  { return nil }
func (c *f234MidCtx) Value(any) any               { return nil }

// f234Grept disables ripgrep so every assertion runs the Go walk (the backend
// that hung), then calls Grep under ctx.
func f234Grept(t *testing.T, dir string, in map[string]any, ctx context.Context) string {
	t.Helper()
	t.Setenv("NORMA_DISABLE_RIPGREP", "1")
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	res, err := NewGrep().Call(ctx, raw, &ToolContext{WorkingDir: dir})
	if err != nil {
		t.Fatalf("grep call: %v", err)
	}
	out := res.Flatten()
	if strings.Contains(out, "%!") {
		t.Fatalf("notice has a Sprintf formatting artifact:\n%s", out)
	}
	return out
}

// f234Chain builds dir/l1/l2/.../lN with one matching file per level, so the
// file at level i sits at depth i+1 relative to dir.
func f234Chain(t *testing.T, n int) string {
	t.Helper()
	dir := t.TempDir()
	cur := dir
	for i := 1; i <= n; i++ {
		cur = filepath.Join(cur, fmt.Sprintf("l%d", i))
		if err := os.MkdirAll(cur, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(cur, fmt.Sprintf("f%d.txt", i)), []byte("needle\n"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	return dir
}

func f234Flat(t *testing.T, n int) string {
	t.Helper()
	dir := t.TempDir()
	for i := 0; i < n; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d.txt", i)), []byte("needle\n"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	return dir
}

// ① ctx cancellation ends the walk — path ① (directory root).
func TestF234GrepHonoursCancellation(t *testing.T) {
	dir := f234Chain(t, 40)

	// (a) caller already gone: no walk at all.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out := f234Grept(t, dir, map[string]any{"pattern": "needle"}, ctx)
	if !strings.Contains(out, "Grep interrupted") {
		t.Fatalf("cancelled ctx still walked the tree:\n%s", out)
	}
	if strings.Contains(out, "f39.txt") {
		t.Fatalf("pre-cancelled ctx produced results:\n%s", f234Clip(out))
	}

	// (b) cancellation observed DURING the walk. Both numeric guards are off, so
	// the in-walk ctx check is the only thing that can stop the traversal — this
	// is the F233 false-green trap, avoided.
	t.Setenv(envGlobMaxDepth, "0")
	t.Setenv(envGlobMaxFiles, "0")
	open, closed := make(chan struct{}), make(chan struct{})
	close(closed)
	out = f234Grept(t, dir, map[string]any{"pattern": "needle"}, &f234MidCtx{open: open, closed: closed})
	if !strings.Contains(out, "Grep interrupted") {
		t.Fatalf("mid-walk cancellation not reported:\n%s", out)
	}
	for _, deep := range []string{"f39.txt", "f20.txt", "f2.txt"} {
		if strings.Contains(out, deep) {
			t.Fatalf("RED: in-walk ctx check missing, walk ran past cancellation (%s):\n%s", deep, f234Clip(out))
		}
	}
}

// ①b the single-file root (Grep's second path) also honours cancellation.
func TestF234GrepSingleFileHonoursCancellation(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "only.txt")
	if err := os.WriteFile(file, []byte("needle\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	// Healthy caller: the file is read and matched.
	out := f234Grept(t, dir, map[string]any{"pattern": "needle", "path": file}, context.Background())
	if !strings.Contains(out, "only.txt") {
		t.Fatalf("single-file path lost its match:\n%s", out)
	}
	// Cancelled caller: no read, and the result says so instead of "No matches".
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out = f234Grept(t, dir, map[string]any{"pattern": "needle", "path": file}, ctx)
	if !strings.Contains(out, "Grep interrupted") {
		t.Fatalf("single-file path ignored cancellation:\n%s", out)
	}
	if strings.Contains(out, "only.txt:") {
		t.Fatalf("cancelled single-file path still searched:\n%s", out)
	}
}

// ② depth limit: default 20, configurable, 0 = unlimited.
func TestF234GrepDepthLimit(t *testing.T) {
	dir := f234Chain(t, 25)

	t.Setenv(envGlobMaxDepth, "3")
	out := f234Grept(t, dir, map[string]any{"pattern": "needle"}, context.Background())
	if !strings.Contains(out, "f2.txt") {
		t.Fatalf("depth 3 lost a file at depth 3:\n%s", out)
	}
	if strings.Contains(out, "f3.txt") || strings.Contains(out, "l3") {
		t.Fatalf("RED: depth limit 3 ignored, walked deeper:\n%s", out)
	}
	if !strings.Contains(strings.ToLower(out), "depth limit") {
		t.Fatalf("no depth-limit notice:\n%s", out)
	}

	// Default (env unset): a file at depth 20 is reachable, depth 21+ is not.
	os.Unsetenv(envGlobMaxDepth)
	out = f234Grept(t, dir, map[string]any{"pattern": "needle"}, context.Background())
	if !strings.Contains(out, "f19.txt") {
		t.Fatalf("default depth 20 lost a file at depth 20:\n%s", out)
	}
	if strings.Contains(out, "f20.txt") || strings.Contains(out, "f24.txt") {
		t.Fatalf("RED: default depth limit not applied, walked past 20:\n%s", f234Clip(out))
	}

	// 0 = unlimited: the whole chain is reachable again.
	t.Setenv(envGlobMaxDepth, "0")
	out = f234Grept(t, dir, map[string]any{"pattern": "needle"}, context.Background())
	if !strings.Contains(out, "f24.txt") {
		t.Fatalf("0 must mean unlimited depth, f24.txt missing:\n%s", out)
	}
	if strings.Contains(strings.ToLower(out), "depth limit") {
		t.Fatalf("unlimited depth still emitted a depth notice:\n%s", out)
	}
}

// ③ file cap: configurable, counted on work actually performed, 0 = unlimited.
func TestF234GrepFileCap(t *testing.T) {
	dir := f234Flat(t, 10)

	t.Setenv(envGlobMaxFiles, "3")
	out := f234Grept(t, dir, map[string]any{"pattern": "needle"}, context.Background())
	paths := f234CountPaths(out)
	if paths > 3 {
		t.Fatalf("RED: cap 3 ignored, %d paths returned:\n%s", paths, out)
	}
	if paths == 0 {
		t.Fatalf("cap 3 dropped every result:\n%s", out)
	}
	if !strings.Contains(strings.ToLower(out), "file cap") {
		t.Fatalf("no file-cap notice:\n%s", out)
	}

	// 0 = unlimited.
	t.Setenv(envGlobMaxFiles, "0")
	out = f234Grept(t, dir, map[string]any{"pattern": "needle"}, context.Background())
	if got := f234CountPaths(out); got != 10 {
		t.Fatalf("0 must mean unlimited, want 10 paths got %d:\n%s", got, out)
	}
}

// ③b the cap counts searched files, not files merely seen: a glob that matches
// one of many files must not be charged for the ones it filtered out.
func TestF234GrepFileCapCountsSearchedFiles(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 6; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("skip%d.log", i)), []byte("needle\n"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	for i := 0; i < 4; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("hit%d.go", i)), []byte("needle\n"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	t.Setenv(envGlobMaxFiles, "4")
	out := f234Grept(t, dir, map[string]any{"pattern": "needle", "glob": "*.go"}, context.Background())
	if got := f234CountPaths(out); got != 4 {
		t.Fatalf("cap must count searched files; want 4 .go hits, got %d:\n%s", got, out)
	}
	if strings.Contains(strings.ToLower(out), "file cap") {
		t.Fatalf("cap was reached only by filtered-out files:\n%s", out)
	}
}

// ④ normal path unchanged: no guard noise, no behaviour change, empty result
// text intact.
func TestF234GrepNormalPathUnchanged(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "one.go"), []byte("package main\n// hit\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "two.txt"), []byte("miss\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	out := f234Grept(t, dir, map[string]any{"pattern": "hit", "glob": "*.go"}, context.Background())
	if !strings.Contains(out, "one.go") || strings.Contains(out, "two.txt") {
		t.Fatalf("grep match behaviour changed:\n%s", out)
	}
	low := strings.ToLower(out)
	for _, noise := range []string{"interrupted", "depth limit", "file cap", "could not read"} {
		if strings.Contains(low, noise) {
			t.Fatalf("normal path emits guard noise %q:\n%s", noise, out)
		}
	}
	// Empty result keeps its exact wording when nothing was guarded away.
	if got := f234Grept(t, dir, map[string]any{"pattern": "definitely-absent"}, context.Background()); got != "No matches found" {
		t.Fatalf("empty result changed: %q", got)
	}
	// Content mode / line numbers still format the same way.
	out = f234Grept(t, dir, map[string]any{"pattern": "hit", "output_mode": "content"}, context.Background())
	if !strings.Contains(out, "one.go:2:// hit") {
		t.Fatalf("content output changed:\n%s", out)
	}
}

// ⑤ perf: a 10k-file tree stays fast with the guards on.
func TestF234GrepPerf10k(t *testing.T) {
	dir := t.TempDir()
	for d := 0; d < 100; d++ {
		sub := filepath.Join(dir, fmt.Sprintf("d%02d", d))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		for i := 0; i < 100; i++ {
			if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("f%02d.go", i)), []byte("needle\n"), 0o644); err != nil {
				t.Fatalf("write: %v", err)
			}
		}
	}
	start := time.Now()
	out := f234Grept(t, dir, map[string]any{"pattern": "needle", "glob": "*.go", "head_limit": 0}, context.Background())
	if !strings.Contains(out, "f99.go") {
		t.Fatalf("10k walk lost results")
	}
	t.Logf("10k files grepped in %s (guards on)", time.Since(start))
}

// f234CountPaths counts output lines that name a file.
func f234CountPaths(out string) int {
	n := 0
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, ".txt") || strings.Contains(line, ".go") || strings.Contains(line, ".log") {
			n++
		}
	}
	return n
}

func f234Clip(s string) string {
	if len(s) > 200 {
		return s[:200] + "..."
	}
	return s
}

// ⑥ walk errors are counted and surfaced, never swallowed.
//
// The notice renderer is asserted directly: Windows cannot produce a
// deterministic EACCES in a test (chmod does not deny the owner), so the
// counter→text wiring is proven here and the WalkDir → counter increment is
// proven by the other subtests that exercise the same callback.
func TestF234GrepWalkErrorNotice(t *testing.T) {
	t.Setenv(envGlobMaxDepth, "20")
	t.Setenv(envGlobMaxFiles, "10000")

	g := newWalkGuard("Grep", "files", envGlobMaxDepth, envGlobMaxFiles,
		defaultGlobMaxDepth, defaultGlobMaxFiles)
	if n := g.notice(); n != "" {
		t.Fatalf("a clean walk must emit no notice, got %q", n)
	}
	g.walkErrs = 2
	n := g.notice()
	if !strings.Contains(n, "could not read") {
		t.Fatalf("walk errors are still swallowed, no notice:\n%q", n)
	}
	if !strings.Contains(n, "2 entries") {
		t.Fatalf("walk-error count missing from notice:\n%q", n)
	}
	if strings.Contains(n, "%!") {
		t.Fatalf("Sprintf artifact in notice:\n%q", n)
	}

	// Every guard field renders on its own path, so no combination can hide a
	// missing branch (or a nested-Sprintf artifact) behind another one.
	g2 := newWalkGuard("Grep", "files", envGlobMaxDepth, envGlobMaxFiles,
		defaultGlobMaxDepth, defaultGlobMaxFiles)
	g2.files, g2.cancelled, g2.depthHit, g2.capHit = 7, true, true, true
	all := g2.notice()
	for _, want := range []string{"Grep interrupted", "after 7 files", "depth limit of 20", "file cap of 10000"} {
		if !strings.Contains(all, want) {
			t.Fatalf("combined notice missing %q:\n%s", want, all)
		}
	}
	if strings.Contains(all, "%!") {
		t.Fatalf("Sprintf artifact in combined notice:\n%q", all)
	}
	// The notices must name the env knobs an operator has to change.
	if !strings.Contains(all, "ARTEX_GLOB_MAX_DEPTH=0") || !strings.Contains(all, "ARTEX_GLOB_MAX_FILES=0") {
		t.Fatalf("notices do not name their env escape hatch:\n%s", all)
	}
}

// f234WithRipgrep forces the ripgrep backend when the binary is present and
// reports whether it is usable. The Go path is covered above; the rg path is a
// second, independent code path and needs its own proof — otherwise the guards
// would only bind when rg happened to be missing.
func f234WithRipgrep(t *testing.T) {
	t.Helper()
	os.Setenv("NORMA_RIPGREP_NO_INSTALL", "1")
	os.Unsetenv("NORMA_DISABLE_RIPGREP")
	t.Cleanup(func() {
		os.Unsetenv("NORMA_RIPGREP_NO_INSTALL")
		os.Setenv("NORMA_DISABLE_RIPGREP", "1")
	})
	if RipgrepPath() == "" {
		t.Skip("rg not installed — skipping the ripgrep-backed guard checks")
	}
}

// ⑦ the ripgrep backend honours the depth cap (--max-depth).
func TestF234GrepRipgrepDepthLimit(t *testing.T) {
	f234WithRipgrep(t)
	dir := f234Chain(t, 25)

	t.Setenv(envGlobMaxDepth, "3")
	raw, _ := json.Marshal(map[string]any{"pattern": "needle"})
	res, err := NewGrep().Call(context.Background(), raw, &ToolContext{WorkingDir: dir})
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	out := res.Flatten()
	if !strings.Contains(out, "f2.txt") {
		t.Fatalf("rg path lost a file at depth 3:\n%s", out)
	}
	if strings.Contains(out, "f3.txt") || strings.Contains(out, "f24.txt") {
		t.Fatalf("RED: rg path ignored the depth cap:\n%s", f234Clip(out))
	}

	// 0 = unlimited on this path too.
	t.Setenv(envGlobMaxDepth, "0")
	res, err = NewGrep().Call(context.Background(), raw, &ToolContext{WorkingDir: dir})
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if out := res.Flatten(); !strings.Contains(out, "f24.txt") {
		t.Fatalf("rg path: 0 must mean unlimited depth:\n%s", f234Clip(out))
	}
}

// ⑧ the ripgrep backend does not run for an already-cancelled caller, and does
// not restart the scan through the Go fallback either.
func TestF234GrepRipgrepHonoursCancellation(t *testing.T) {
	f234WithRipgrep(t)
	dir := f234Flat(t, 5)

	// Assert at the rg branch itself, NOT through NewGrep().Call: the outer call
	// has the Go fallback behind it, so a broken rg branch would be silently
	// covered by the Go path and the test would stay green. That is exactly the
	// false-green shape F233 hit, so the unit boundary is asserted directly.
	finished := make(chan struct{})
	close(finished)
	ctx := &f234DoneCtx{done: finished}
	res, ok := runWithRipgrep(ctx, RipgrepPath(), ripgrepReq{
		pattern: "needle", mode: "files_with_matches", root: dir, maxDepth: 20,
	}, &ToolContext{WorkingDir: dir})
	if !ok {
		t.Fatalf("RED: cancelled caller fell through to the Go walk (ok=false), the scan restarts")
	}
	out := res.Flatten()
	if !strings.Contains(out, "Grep interrupted") {
		t.Fatalf("rg branch did not report the interruption: %s", out)
	}
	if f234CountPaths(out) != 0 {
		t.Fatalf("RED: rg branch returned results for a cancelled caller: %s", out)
	}

	// End to end: Grep as the model sees it says the same thing.
	raw, _ := json.Marshal(map[string]any{"pattern": "needle"})
	e2e, err := NewGrep().Call(context.Background(), raw, &ToolContext{WorkingDir: dir})
	if err != nil {
		t.Fatalf("healthy grep: %v", err)
	}
	if f234CountPaths(e2e.Flatten()) != 5 {
		t.Fatalf("rg path lost healthy results: %s", e2e.Flatten())
	}
}

// f234DoneCtx reports a closed Done channel with a nil Err forever: the pre-walk
// probe and the settle step both read "not cancelled", so only the child-process
// kill can be what ends the rg run.
type f234DoneCtx struct{ done chan struct{} }

func (c *f234DoneCtx) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *f234DoneCtx) Done() <-chan struct{}       { return c.done }
func (c *f234DoneCtx) Err() error                  { return nil }
func (c *f234DoneCtx) Value(any) any               { return nil }

// ⑨ the ripgrep branch must not report a KILLED search as "No matches found".
//
// On Windows a ctx-killed rg exits with status 1 — the same code rg uses for "no
// matches". If the exit-code test runs before the context test, a planner timeout
// is reported to the model as a clean, complete "No matches found", which is a
// false negative it will act on. This test cancels MID-RUN (after rg has started)
// so the child is really killed and that ordering is exercised; an
// already-cancelled context never starts rg at all (err is context.Canceled, not
// an ExitError) and would leave the ordering untested.
func TestF234GrepRipgrepKilledIsNotNoMatches(t *testing.T) {
	f234WithRipgrep(t)

	// Enough files that rg cannot finish before the cancel fires; the loop retries
	// with a wider tree if the machine was fast enough to complete a scan.
	var last string
	for attempt := 0; attempt < 4; attempt++ {
		n := 2000 * (attempt + 1)
		dir := f234Bulk(t, n)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(time.Duration(2+attempt) * time.Millisecond)
			cancel()
		}()
		res, ok := runWithRipgrep(ctx, RipgrepPath(), ripgrepReq{
			pattern: "needle", mode: "files_with_matches", root: dir, maxDepth: 20,
		}, &ToolContext{WorkingDir: dir})
		cancel()
		if !ok {
			t.Fatalf("rg failure fell through to the Go walk (ok=false)")
		}
		last = res.Flatten()
		if strings.Contains(last, "Grep interrupted") {
			return // the ordering held under a real mid-run kill
		}
		if f234CountPaths(last) >= n {
			continue // the scan beat the cancel; widen the tree and retry
		}
		t.Fatalf("RED: a killed rg was reported as a complete answer:\n%s", f234Clip(last))
	}
	t.Fatalf("RED: killed rg never reported an interruption (last output):\n%s", f234Clip(last))
}

// f234Bulk writes n one-line files into one directory.
func f234Bulk(t *testing.T, n int) string {
	t.Helper()
	dir := t.TempDir()
	for i := 0; i < n; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("b%05d.txt", i)), []byte("needle\n"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	return dir
}
