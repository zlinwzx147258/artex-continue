package agent

import (
	"strings"
	"testing"
	"time"
)

// TestChatNowVarRenders verifies the universal {{.Now}} runtime variable: a custom
// (chat) agent prompt referencing it renders the live server time each turn, rather
// than failing template execution and falling back to DefaultAssistantPrompt.
func TestChatNowVarRenders(t *testing.T) {
	prev := PromptOverride
	defer func() { PromptOverride = prev }()

	PromptOverride = func(key string) (string, bool) {
		if key == "tec_benchmark" {
			return "当前时间：{{.Now}}", true
		}
		return "", false
	}

	out := chatSystem("tec_benchmark", "/app/data", "/tmp/x")
	if !strings.Contains(out, "当前时间：") {
		t.Fatalf("custom prompt body missing, likely fell back to default: %q", out)
	}
	year := time.Now().Format("2006")
	if !strings.Contains(out, year) {
		t.Fatalf("{{.Now}} did not render the live time (want year %s): %q", year, out)
	}
}

// TestNowStrHourCoarseStability guards prefix-cache stability for prompts that
// reference {{.Now}}: timestamps within the same hour must render byte-identical
// (no per-second or per-minute churn that would invalidate KV cache on every turn).
func TestNowStrHourCoarseStability(t *testing.T) {
	prevClock := nowClock
	t.Cleanup(func() { nowClock = prevClock })

	prevOverride := PromptOverride
	t.Cleanup(func() { PromptOverride = prevOverride })
	PromptOverride = func(key string) (string, bool) {
		if key == "tec_benchmark" {
			return "当前时间：{{.Now}}", true
		}
		return "", false
	}

	loc := time.FixedZone("CST", 8*3600)
	nowClock = func() time.Time { return time.Date(2026, 12, 14, 14, 1, 5, 0, loc) }
	out1 := chatSystem("tec_benchmark", "/app/data", "/tmp/x")

	nowClock = func() time.Time { return time.Date(2026, 12, 14, 14, 59, 58, 0, loc) }
	out2 := chatSystem("tec_benchmark", "/app/data", "/tmp/x")

	if out1 != out2 {
		t.Fatalf("{{.Now}} churned within the same hour:\n  t1=%q\n  t2=%q", out1, out2)
	}
	if !strings.Contains(out1, "2026-12-14 14:00 CST") {
		t.Fatalf("unexpected coarse {{.Now}} format: %q", out1)
	}
}

// TestChatDataDirVarRenders verifies the universal {{.DataDir}} runtime variable:
// a custom prompt referencing it renders the server data root (s.m.dir), rather
// than failing template execution and falling back to DefaultAssistantPrompt.
func TestChatDataDirVarRenders(t *testing.T) {
	prev := PromptOverride
	defer func() { PromptOverride = prev }()

	PromptOverride = func(key string) (string, bool) {
		return "数据根目录：{{.DataDir}}", true
	}

	out := chatSystem("tec_benchmark", "/app/data", "/tmp/x")
	if !strings.Contains(out, "数据根目录：/app/data") {
		t.Fatalf("{{.DataDir}} did not render the data root: %q", out)
	}
}

// TestChatUnknownVarFallsBack verifies an out-of-catalog {{.X}} still degrades
// safely to the default assistant prompt (never a half-rendered prompt).
func TestChatUnknownVarFallsBack(t *testing.T) {
	prev := PromptOverride
	defer func() { PromptOverride = prev }()

	PromptOverride = func(key string) (string, bool) {
		return "引用了不存在的变量：{{.Bogus}}", true
	}

	out := chatSystem("whatever", "/app/data", "/tmp/x")
	if strings.Contains(out, "引用了不存在的变量") {
		t.Fatalf("broken template should have fallen back, got custom body: %q", out)
	}
	if !strings.Contains(out, DefaultAssistantPrompt) {
		t.Fatalf("expected fallback to DefaultAssistantPrompt, got: %q", out)
	}
}
