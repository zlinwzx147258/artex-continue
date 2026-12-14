package tool

// F233: Glob's WalkDir was unbounded in three ways at once — no context check
// (a planner round could not be interrupted: one call blocked 25+ minutes with
// the round frozen), no depth limit, and no file cap. It also returned nil for
// every walk error, so permission-denied and path-too-long read as "no match".
//
// These tests are the red/green evidence; each one fails on the pre-F233 code.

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

const (
	envDepth = "ARTEX_GLOB_MAX_DEPTH"
	envFiles = "ARTEX_GLOB_MAX_FILES"
)

func f233Glob(t *testing.T, dir, pattern string, ctx context.Context) (Result, error) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"pattern": pattern})
	return NewGlob().Call(ctx, raw, &ToolContext{WorkingDir: dir})
}

func f233MustGlob(t *testing.T, dir, pattern string) string {
	t.Helper()
	res, err := f233Glob(t, dir, pattern, context.Background())
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	return res.Flatten()
}

// f233Chain builds dir/l1/l2/.../lN, each level holding one matching file, so
// the file at level N has depth N+1 relative to dir.
func f233Chain(t *testing.T, n int) string {
	t.Helper()
	dir := t.TempDir()
	cur := dir
	for i := 1; i <= n; i++ {
		cur = filepath.Join(cur, fmt.Sprintf("l%d", i))
		if err := os.MkdirAll(cur, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(cur, fmt.Sprintf("f%d.txt", i)), []byte("x"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	return dir
}

// f233MidCtx passes the pre-walk Err() probe but reports a closed Done channel to
// the in-walk check. That isolates the mid-walk guard from the "caller already
// gone" early return, so deleting the in-walk check cannot hide behind it.
type f233MidCtx struct {
	probes int
	done   chan struct{}
}

func (c *f233MidCtx) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *f233MidCtx) Done() <-chan struct{}       { return c.done }
func (c *f233MidCtx) Err() error {
	c.probes++
	if c.probes > 1 {
		return context.Canceled
	}
	return nil
}
func (c *f233MidCtx) Value(any) any { return nil }

// ① ctx cancellation actually ends the walk.
func TestF233GlobHonoursCancellation(t *testing.T) {
	dir := f233Chain(t, 40)

	// (a) caller already gone: no walk at all.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out := f233MustGlobCtx(t, dir, ctx)
	if !strings.Contains(out, "Glob interrupted") {
		t.Fatalf("cancelled ctx still walked the whole tree: %s", out)
	}

	// (b) cancellation observed DURING the walk. Numeric guards are disabled so
	// the in-walk ctx check is the only thing that can stop it.
	t.Setenv(envDepth, "0")
	t.Setenv(envFiles, "0")
	done := make(chan struct{})
	close(done)
	out2 := f233MustGlobCtx(t, dir, &f233MidCtx{done: done})
	if !strings.Contains(out2, "Glob interrupted") {
		t.Fatalf("mid-walk cancellation not reported: %s", out2)
	}
	if strings.Contains(out2, "f39.txt") || strings.Contains(out2, "f30.txt") {
		t.Fatalf("RED: in-walk ctx check missing, walk ran past cancellation: %s", f233Clip(out2))
	}
}

func f233MustGlobCtx(t *testing.T, dir string, ctx context.Context) string {
	t.Helper()
	res, err := f233Glob(t, dir, "**/*.txt", ctx)
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	return res.Flatten()
}

// ② depth limit: default 20, configurable, 0 = unlimited.
func TestF233GlobDepthLimit(t *testing.T) {
	dir := f233Chain(t, 25)

	t.Setenv(envDepth, "3")
	out := f233MustGlob(t, dir, "**/*.txt")
	if !strings.Contains(out, "l2") || strings.Contains(out, "l4") {
		t.Fatalf("explicit depth limit 3 not honoured:\n%s", out)
	}
	if !strings.Contains(strings.ToLower(out), "depth limit") {
		t.Fatalf("no depth-limit notice:\n%s", out)
	}
	if strings.Contains(out, "%!") {
		t.Fatalf("notice has a Sprintf formatting artifact:\n%s", out)
	}

	// Default (env unset): the deepest documented depth is 20, so the file at
	// depth 20 is reachable and depth 21+ is not.
	os.Unsetenv(envDepth)
	out = f233MustGlob(t, dir, "**/*.txt")
	if !strings.Contains(out, "l19") {
		t.Fatalf("default depth 20 lost a file at depth 20:\n%s", out)
	}
	if strings.Contains(out, "l20") || strings.Contains(out, "l24") {
		t.Fatalf("RED: default depth limit not applied, walked past 20:\n%s", out)
	}
}

// ③ file cap: configurable, and 0 = unlimited.
func TestF233GlobFileCap(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 10; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d.txt", i)), []byte("x"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	t.Setenv(envFiles, "3")
	out := f233MustGlob(t, dir, "*.txt")
	paths := 0
	for _, line := range strings.Split(out, "\n") {
		if strings.HasSuffix(strings.TrimSpace(line), ".txt") {
			paths++
		}
	}
	if paths > 3 {
		t.Fatalf("RED: cap 3 ignored, %d paths returned:\n%s", paths, out)
	}
	if !strings.Contains(strings.ToLower(out), "file cap") {
		t.Fatalf("no file-cap notice:\n%s", out)
	}
}

// ④ normal path unchanged; 0 disables both guards.
func TestF233GlobNormalPathUnchanged(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "one.go"), []byte("package main\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "two.txt"), []byte("x\n"), 0o644)

	out := f233MustGlob(t, dir, "**/*.go")
	if !strings.Contains(out, "one.go") || strings.Contains(out, "two.txt") {
		t.Fatalf("glob match behaviour changed:\n%s", out)
	}
	low := strings.ToLower(out)
	for _, noise := range []string{"glob interrupted", "depth limit", "file cap", "could not be read"} {
		if strings.Contains(low, noise) {
			t.Fatalf("normal path emits guard noise %q:\n%s", noise, out)
		}
	}
	if got := f233MustGlob(t, t.TempDir(), "**/*.go"); got != "No files found" {
		t.Fatalf("empty result changed: %q", got)
	}

	// 0 = unlimited for both knobs, so a deep tree is fully reachable again.
	t.Setenv(envDepth, "0")
	t.Setenv(envFiles, "0")
	deep := f233Chain(t, 25)
	if got := f233MustGlob(t, deep, "**/*.txt"); !strings.Contains(got, "l24") {
		t.Fatalf("0 must mean unlimited depth, l24 missing:\n%s", got)
	}
}

// ⑤ perf: a 10k-file tree stays fast with the guards on.
func TestF233GlobPerf10k(t *testing.T) {
	dir := t.TempDir()
	for d := 0; d < 100; d++ {
		sub := filepath.Join(dir, fmt.Sprintf("d%02d", d))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		for i := 0; i < 100; i++ {
			if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("f%02d.go", i)), []byte("x"), 0o644); err != nil {
				t.Fatalf("write: %v", err)
			}
		}
	}
	start := time.Now()
	out := f233MustGlob(t, dir, "**/*.go")
	elapsed := time.Since(start)
	if !strings.Contains(out, "f99.go") {
		t.Fatalf("10k walk lost results")
	}
	t.Logf("10k files walked in %s (guards on)", elapsed)
	if elapsed > 20*time.Second {
		t.Fatalf("10k walk too slow: %s", elapsed)
	}
}

func f233Clip(s string) string {
	if len(s) > 160 {
		return s[:160] + "..."
	}
	return s
}
