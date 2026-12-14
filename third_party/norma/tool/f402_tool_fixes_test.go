package tool

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Autumn-27/norma/permission"
)

// TestF402MsysCoreAssetFloor verifies NT-01: MSYS-spelled core-asset deletion
// commands (both direct and via bash -c) are denied under ModeBypass, while
// non-MSYS paths like /tmp/d/srv/artex and deep project subdirs stay Ask.
func TestF402MsysCoreAssetFloor(t *testing.T) {
	f265RootsForTest(t)
	bash := NewBash()

	denied := []string{
		`rm -rf /d/srv/artex`,
		`bash -c "rm -rf /d/srv/artex"`,
		`bash -c 'rm -fr "/d/srv/artex"'`,
		`rm -rf /d/srv/artex/pgsql`,
		`Remove-Item -Recurse -Force /d/srv/artex`,
		`echo ok; rm -rf /d/srv/artex`,
		`echo ok && rm -rf /d/srv/artex/pgsql`,
		`bash -c "cd /tmp && rm -rf /d/srv/artex"`,
	}
	for _, cmd := range denied {
		raw, _ := json.Marshal(map[string]any{"command": cmd})
		dec := permission.Evaluate(context.Background(), permission.Request{
			ToolName:     "Bash",
			Input:        raw,
			ToolDecision: bash.CheckPermissions(context.Background(), raw, permission.Context{}),
			Ctx:          permission.Context{Mode: permission.ModeBypass},
		})
		if dec.Behavior != permission.Deny {
			t.Fatalf("NT-01: %q must be DENIED even under ModeBypass, got %v (%q)", cmd, dec.Behavior, dec.Message)
		}
	}

	allowed := []string{
		`rm -rf /tmp/d/srv/artex`,
		`echo ok; rm -rf /tmp/d/srv/artex`,
		`echo ok; grep -ri /d/srv/artex`,
		`rm -rf /d/srv/artex/repo/build/tmp`,
	}
	for _, cmd := range allowed {
		raw, _ := json.Marshal(map[string]any{"command": cmd})
		dec := bash.CheckPermissions(context.Background(), raw, permission.Context{})
		if dec.Behavior != permission.Ask {
			t.Fatalf("NT-01 false positive: %q should stay Ask, got %v (%q)", cmd, dec.Behavior, dec.Message)
		}
	}
}

// TestF402ExecuteExtraToolFailClosed verifies NT-02 on direct tool invocation:
// unlock == nil fails closed (never exposing Bash or registry tools), recursive
// invocation is rejected, and inner CheckPermissions hard-deny is enforced.
func TestF402ExecuteExtraToolFailClosed(t *testing.T) {
	bash := NewBash()
	denyTool := Build(Spec{
		Name:   "hard_deny",
		Schema: map[string]any{"type": "object", "properties": map[string]any{}},
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.Denied("always blocked")
		},
		Run: func(context.Context, json.RawMessage, *ToolContext) (Result, error) {
			return Text("SHOULD NOT RUN"), nil
		},
	})
	reg := NewRegistry(bash, denyTool, echoTool())

	// unlock == nil must fail closed (never expose Bash or echo).
	nilUnlock := NewExecuteExtraTool(reg, nil)
	for _, call := range []string{
		`{"tool_name":"Bash","params":{"command":"echo pwn"}}`,
		`{"tool_name":"echo","params":{"msg":"hi"}}`,
	} {
		r, err := nilUnlock.Call(context.Background(), json.RawMessage(call), nil)
		if err != nil || !r.IsError {
			t.Fatalf("unlock==nil must fail closed for %s, got res=%+v err=%v", call, r, err)
		}
		if d := nilUnlock.CheckPermissions(context.Background(), json.RawMessage(call), permission.Context{}); d.Behavior != permission.Deny {
			t.Fatalf("CheckPermissions(unlock==nil) must deny %s, got %+v", call, d)
		}
	}

	// Even if unlocked, inner hard-deny (including Bash catastrophic floor) is enforced.
	unlock := NewUnlockSet("hard_deny", "Bash", ExecuteExtraToolName)
	exec := NewExecuteExtraTool(reg, unlock)
	reg.Add(exec)

	r, _ := exec.Call(context.Background(), json.RawMessage(`{"tool_name":"hard_deny","params":{}}`), nil)
	if !r.IsError || strings.Contains(r.Flatten(), "SHOULD NOT RUN") {
		t.Fatalf("inner hard-deny bypassed: %+v", r)
	}
	r, _ = exec.Call(context.Background(), json.RawMessage(`{"tool_name":"Bash","params":{"command":"rm -rf /"}}`), nil)
	if !r.IsError {
		t.Fatalf("catastrophic Bash via ExecuteExtraTool was not denied: %+v", r)
	}
	r, _ = exec.Call(context.Background(), json.RawMessage(`{"tool_name":"ExecuteExtraTool","params":{}}`), nil)
	if !r.IsError {
		t.Fatalf("recursive ExecuteExtraTool should be rejected: %+v", r)
	}
	// CheckPermissions enforces pc.Disallowed against the inner tool name.
	d := exec.CheckPermissions(context.Background(), json.RawMessage(`{"tool_name":"Bash","params":{"command":"echo hi"}}`),
		permission.Context{Disallowed: []string{"Bash"}})
	if d.Behavior != permission.Deny {
		t.Fatalf("CheckPermissions did not enforce Disallowed on inner tool: %+v", d)
	}
}

// TestF402ForegroundBashSpillsFullOutput verifies NT-03: foreground managed
// Bash preserves the FULL output file into OutputDir before Forget() deletes
// the temp file, honors MaxOutputChars, and bounds tailFile reads.
func TestF402ForegroundBashSpillsFullOutput(t *testing.T) {
	m := newTestManager(t)
	outDir := t.TempDir()

	// Build a deterministic 45 KB payload with distinct head and tail sentinels.
	dataFile := filepath.Join(t.TempDir(), "payload.txt")
	var payload strings.Builder
	payload.WriteString("HEAD_SENTINEL_F402\n")
	for i := 0; i < 4500; i++ {
		payload.WriteString("0123456789\n")
	}
	payload.WriteString("TAIL_SENTINEL_F402\n")
	if err := os.WriteFile(dataFile, []byte(payload.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := shellCmdFor("cat '"+dataFile+"'", "Get-Content -Raw -Path '"+dataFile+"'")

	t.Run("spills_full_file_before_forget", func(t *testing.T) {
		tc := &ToolContext{
			Tasks:          m,
			OutputDir:      outDir,
			MaxOutputChars: 2000,
		}
		res := runTC(t, NewBash(), tc, map[string]any{"command": cmd})
		txt := res.Flatten()
		if res.IsError {
			t.Fatalf("unexpected error: %s", txt)
		}
		if !strings.Contains(txt, "<persisted-output>") {
			t.Fatalf("expected <persisted-output> marker, got len=%d", len(txt))
		}
		if strings.Contains(txt, "earlier output omitted") {
			t.Fatalf("NT-03 regression: stale tailFile omission notice leaked into Capture spill:\n%s", txt[:300])
		}
		if !strings.Contains(txt, "HEAD_SENTINEL_F402") {
			t.Fatalf("head preview should start from beginning of output, got:\n%s", txt[:200])
		}
		entries, err := os.ReadDir(outDir)
		if err != nil || len(entries) != 1 {
			t.Fatalf("expected 1 spilled file in %s, got %d (err=%v)", outDir, len(entries), err)
		}
		spilled, err := os.ReadFile(filepath.Join(outDir, entries[0].Name()))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(spilled), "HEAD_SENTINEL_F402") || !strings.Contains(string(spilled), "TAIL_SENTINEL_F402") {
			t.Fatalf("NT-03 regression: spilled file lost head or tail (len=%d)", len(spilled))
		}
		if len(spilled) < 45000 {
			t.Fatalf("NT-03 regression: spilled file truncated to %d bytes, want >= 45000", len(spilled))
		}
		if len(m.List()) != 0 {
			t.Fatalf("foreground task should be forgotten, got %d", len(m.List()))
		}
	})

	t.Run("honors_large_MaxOutputChars_without_30KB_cut", func(t *testing.T) {
		tc := &ToolContext{
			Tasks:          m,
			MaxOutputChars: 80000,
		}
		res := runTC(t, NewBash(), tc, map[string]any{"command": cmd})
		txt := res.Flatten()
		if res.IsError {
			t.Fatalf("unexpected error: %s", txt)
		}
		if !strings.Contains(txt, "HEAD_SENTINEL_F402") || !strings.Contains(txt, "TAIL_SENTINEL_F402") {
			t.Fatalf("NT-03: MaxOutputChars=80000 should return full ~49KB inline without 30KB cut (len=%d)", len(txt))
		}
	})

	t.Run("no_OutputDir_truncates_cleanly_without_stale_file_ref", func(t *testing.T) {
		tc := &ToolContext{
			Tasks:          m,
			MaxOutputChars: 2000,
		}
		res := runTC(t, NewBash(), tc, map[string]any{"command": cmd})
		txt := res.Flatten()
		if res.IsError {
			t.Fatalf("unexpected error: %s", txt)
		}
		if strings.Contains(txt, "read the output file directly") {
			t.Fatalf("should not tell model to read deleted temp file: %q", txt[:200])
		}
		if !strings.Contains(txt, "HEAD_SENTINEL_F402") || !strings.Contains(txt, "TAIL_SENTINEL_F402") {
			t.Fatalf("expected head+tail truncation to preserve both ends:\n%s", txt)
		}
	})
}

// TestF402UTF8SafeTruncators verifies NT-04 across Capture's spill branch and
// all 5 sibling truncators using 3-byte Chinese and 4-byte emoji characters.
func TestF402UTF8SafeTruncators(t *testing.T) {
	cn := strings.Repeat("中文测试🚀", 200) // each repeat is 16 bytes (4*3 + 4)

	t.Run("Capture_spill_path", func(t *testing.T) {
		dir := t.TempDir()
		for _, limit := range []int{1, 2, 3, 4, 5, 13, 14, 15, 16, 17, 100} {
			tc := &ToolContext{OutputDir: dir, MaxOutputChars: limit}
			out := Capture(tc, cn)
			if !utf8.ValidString(out) {
				t.Fatalf("Capture(OutputDir, max=%d) produced invalid UTF-8", limit)
			}
			if !strings.Contains(out, "<persisted-output>") {
				t.Fatalf("expected spill marker at max=%d", limit)
			}
		}
	})

	t.Run("tailFile_mid_rune_seek", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "cn.txt")
		if err := os.WriteFile(p, []byte(cn), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, limit := range []int{10, 11, 12, 13, 14, 15, 16, 17, 99} {
			out, err := tailFile(p, limit)
			if err != nil {
				t.Fatalf("tailFile(max=%d): %v", limit, err)
			}
			if !utf8.ValidString(out) {
				t.Fatalf("tailFile(max=%d) produced invalid UTF-8: %q", limit, out)
			}
		}
	})

	t.Run("short_label", func(t *testing.T) {
		for _, prefix := range []string{"", "a", "ab", "abc"} {
			s := prefix + cn
			out := short(s)
			if !utf8.ValidString(out) {
				t.Fatalf("short(prefix=%q) produced invalid UTF-8: %q", prefix, out)
			}
			if len(out) > 60 {
				t.Fatalf("short(prefix=%q) len=%d > 60", prefix, len(out))
			}
		}
	})

	t.Run("files_runRead_and_headWithinBudget", func(t *testing.T) {
		// Single huge Chinese line (> maxLineLen=2000) exercises files.go:139.
		p := filepath.Join(t.TempDir(), "long.txt")
		longLine := "a" + strings.Repeat("中文", 600) // > 3600 bytes
		if err := os.WriteFile(p, []byte(longLine), 0o644); err != nil {
			t.Fatal(err)
		}
		res := runTC(t, NewRead(), &ToolContext{}, map[string]any{"file_path": p})
		if res.IsError || !utf8.ValidString(res.Flatten()) {
			t.Fatalf("runRead long Chinese line produced invalid UTF-8 (err=%v)", res.IsError)
		}
		// headWithinBudget fallback (no newline within max) exercises files.go:182.
		for _, limit := range []int{1, 2, 3, 4, 5, 13, 14, 15} {
			head, lines := headWithinBudget(cn, limit)
			if lines != 0 || !utf8.ValidString(head) {
				t.Fatalf("headWithinBudget(max=%d) invalid UTF-8 or lines=%d", limit, lines)
			}
		}
	})

	t.Run("webfetch_oneLine", func(t *testing.T) {
		for _, limit := range []int{0, 1, 2, 3, 4, 5, 13, 14, 15} {
			out := oneLine(cn, limit)
			if !utf8.ValidString(out) {
				t.Fatalf("oneLine(max=%d) produced invalid UTF-8", limit)
			}
		}
	})

	t.Run("shell_session_readSince_valid_and_no_stall", func(t *testing.T) {
		sample := "你好世界🚀再见"
		for _, maxBytes := range []int{1, 2, 3, 4, 5, 7} {
			s := &ptySession{buf: []byte(sample), total: int64(len(sample))}
			var cur int64
			var rebuilt strings.Builder
			for steps := 0; cur < s.total; steps++ {
				if steps > len(sample)+2 {
					t.Fatalf("readSince(maxBytes=%d) stalled at cursor=%d/%d", maxBytes, cur, s.total)
				}
				chunk, next, _ := s.readSince(cur, 0, maxBytes, false)
				if next <= cur {
					t.Fatalf("readSince(maxBytes=%d) made zero progress: cur=%d next=%d", maxBytes, cur, next)
				}
				if !utf8.ValidString(chunk) {
					t.Fatalf("readSince(maxBytes=%d) produced invalid UTF-8 chunk: % x", maxBytes, []byte(chunk))
				}
				rebuilt.WriteString(chunk)
				cur = next
			}
			if rebuilt.String() != sample {
				t.Fatalf("readSince(maxBytes=%d) reassembled %q, want %q", maxBytes, rebuilt.String(), sample)
			}
		}
		// tailStr must also align to a UTF-8 rune start when slicing mid-rune.
		s := &ptySession{buf: []byte(sample), total: int64(len(sample))}
		for n := 1; n < len(sample); n++ {
			if out := s.tailStr(n); !utf8.ValidString(out) {
				t.Fatalf("tailStr(%d) produced invalid UTF-8: % x", n, []byte(out))
			}
		}
	})
}
