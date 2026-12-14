package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// F69/OCR-3322: Chat is an EXPORTED method and sessionID used to go straight into
// filepath.Join(c.workDir, "sessions", sessionID) — plus the transcript path and the
// noa archive dir. "../.." therefore escaped <workDir>/sessions/. Every in-tree
// caller passes "conv-<id>" (convSessionID over a validated int64), so the escape was
// unreachable; these tests pin the boundary so a future caller cannot reopen it.
func TestChatRejectsEscapingSessionID(t *testing.T) {
	root := t.TempDir()
	ca := NewChatAgent(nil, "fixture", root, nil, 1000)

	for _, sessionID := range []string{
		"../../etc",
		"..",
		".",
		"",
		"a/b",
		`a\b`,
		"/etc/passwd",
		`C:\Windows`,
		"a\x00b",
	} {
		t.Run(sessionID, func(t *testing.T) {
			// A nil provider would panic if the call got past validation, so reaching
			// the guard (and only the guard) is exactly what this asserts.
			_, err := ca.Chat(context.Background(), "mainagent", sessionID, "hi", 1, 0, false, nil)
			if err == nil {
				t.Fatalf("sessionID %q 未被拒绝，Chat 接受了一个可越界的会话 ID", sessionID)
			}
			if !strings.Contains(err.Error(), "非法会话 ID") {
				t.Fatalf("sessionID %q 的报错应说明是会话 ID 非法，得到 %v", sessionID, err)
			}
			// The guard runs BEFORE MkdirAll, so no session directory may be created
			// at all. Checking <root>/sessions is the reliable form: stat-ing
			// Join(root,"sessions","..") merely normalizes back to root and would
			// "exist" for the ".." case regardless of the guard.
			if _, statErr := os.Stat(filepath.Join(root, "sessions")); statErr == nil {
				t.Fatalf("sessionID %q 仍被用来建目录（<workDir>/sessions 已存在）", sessionID)
			}
		})
	}
}

// A legitimate "conv-<id>" id must pass the guard untouched — the fix must not change
// the behaviour every real caller depends on.
func TestChatAcceptsConvSessionID(t *testing.T) {
	for _, sessionID := range []string{"conv-1", "conv-987654", "chat-probe"} {
		if err := chatSessionIDError(sessionID); err != nil {
			t.Fatalf("合法会话 ID %q 被误拒: %v", sessionID, err)
		}
	}
}

// chatSessionIDError is the whole guard, so pin its accept/reject set directly too.
func TestChatSessionIDErrorClassifiesIDs(t *testing.T) {
	for _, ok := range []string{"conv-42", "a", "a.b", "conv-1-2"} {
		if err := chatSessionIDError(ok); err != nil {
			t.Fatalf("%q 应被接受，得到 %v", ok, err)
		}
	}
	for _, bad := range []string{"", ".", "..", "../x", "x/../y", "a/b", `a\b`, "/abs", `C:\x`, "a\x00"} {
		if err := chatSessionIDError(bad); err == nil {
			t.Fatalf("%q 应被拒绝", bad)
		}
	}
}
