package transcript

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

func TestRecordAndLoadRoundTrip(t *testing.T) {
	s := NewStore(t.TempDir())
	w := s.NewWriter("sess", "")
	w.RecordMessage(llm.UserText("hi"), llm.Usage{})
	w.RecordMessage(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("yo")}}, llm.Usage{InputTokens: 10, OutputTokens: 5})
	if err := w.Err(); err != nil {
		t.Fatalf("write err: %v", err)
	}
	recs, err := s.Load(s.MainPath("sess"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("want 2 records, got %d", len(recs))
	}
	msgs, total := Messages(recs)
	if len(msgs) != 2 || msgs[0].Text() != "hi" || msgs[1].Text() != "yo" {
		t.Fatalf("reconstructed messages wrong: %+v", msgs)
	}
	if total != (llm.Usage{InputTokens: 10, OutputTokens: 5}) {
		t.Fatalf("usage accumulation wrong: %+v", total)
	}
}

// A boundary record is persisted for observability but skipped when
// reconstructing the conversation (compaction rebuilds the working set itself).
func TestBoundaryRecordSkippedInReconstruction(t *testing.T) {
	s := NewStore(t.TempDir())
	w := s.NewWriter("sess", "")
	w.RecordMessage(llm.UserText("before"), llm.Usage{})
	w.RecordBoundary(llm.BoundaryMeta{Trigger: "auto", PreTokens: 1234, MessagesSummarized: 3})
	w.RecordMessage(llm.UserText("after"), llm.Usage{})

	recs, _ := s.Load(s.MainPath("sess"))
	if len(recs) != 3 {
		t.Fatalf("want 3 records on disk (incl. boundary), got %d", len(recs))
	}
	// The boundary record is present and typed.
	var sawBoundary bool
	for _, r := range recs {
		if r.Type == "boundary" {
			sawBoundary = true
			if r.Boundary == nil || r.Boundary.PreTokens != 1234 {
				t.Fatalf("boundary meta not persisted: %+v", r.Boundary)
			}
		}
	}
	if !sawBoundary {
		t.Fatal("boundary record not written")
	}
	// But reconstruction skips it.
	msgs, _ := Messages(recs)
	if len(msgs) != 2 || msgs[0].Text() != "before" || msgs[1].Text() != "after" {
		t.Fatalf("boundary should be skipped in Messages: %+v", msgs)
	}
}

func TestParentChainAndLastUUID(t *testing.T) {
	s := NewStore(t.TempDir())
	w := s.NewWriter("sess", "")
	w.RecordMessage(llm.UserText("a"), llm.Usage{})
	w.RecordMessage(llm.UserText("b"), llm.Usage{})
	recs, _ := s.Load(s.MainPath("sess"))
	if recs[0].ParentUUID != "" {
		t.Fatalf("first record should have no parent, got %q", recs[0].ParentUUID)
	}
	if recs[1].ParentUUID != recs[0].UUID {
		t.Fatalf("chain broken: rec1.parent=%q, rec0.uuid=%q", recs[1].ParentUUID, recs[0].UUID)
	}
	if LastUUID(recs) != recs[1].UUID {
		t.Fatalf("LastUUID mismatch")
	}
	if LastUUID(nil) != "" {
		t.Fatal("LastUUID(nil) should be empty")
	}
}

func TestResumeWriterContinuesChain(t *testing.T) {
	s := NewStore(t.TempDir())
	w := s.NewWriter("sess", "")
	w.RecordMessage(llm.UserText("first"), llm.Usage{})
	recs, _ := s.Load(s.MainPath("sess"))
	last := LastUUID(recs)

	rw := s.ResumeWriter("sess", last)
	rw.RecordMessage(llm.UserText("second"), llm.Usage{})

	recs2, _ := s.Load(s.MainPath("sess"))
	if len(recs2) != 2 {
		t.Fatalf("want 2 records after resume, got %d", len(recs2))
	}
	if recs2[1].ParentUUID != last {
		t.Fatalf("resumed record should chain to %q, got %q", last, recs2[1].ParentUUID)
	}
}

func TestSubagentSidechainPath(t *testing.T) {
	s := NewStore(t.TempDir())
	w := s.NewWriter("sess", "agent1")
	w.RecordMessage(llm.UserText("sub"), llm.Usage{})
	// Written to the sidechain path, not the main file.
	if recs, _ := s.Load(s.AgentPath("sess", "agent1")); len(recs) != 1 || !recs[0].IsSidechain {
		t.Fatalf("subagent record not on sidechain: %+v", recs)
	}
	if recs, _ := s.Load(s.MainPath("sess")); len(recs) != 0 {
		t.Fatalf("main file should be empty, got %d", len(recs))
	}
}

func TestLoadMissingFileIsFreshSession(t *testing.T) {
	s := NewStore(t.TempDir())
	recs, err := s.Load(s.MainPath("does-not-exist"))
	if err != nil || recs != nil {
		t.Fatalf("missing file should yield (nil, nil), got (%v, %v)", recs, err)
	}
}

func TestMessagesFiltersNilAndBoundary(t *testing.T) {
	recs := []Record{
		{Type: "message", Message: &llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock("x")}}, Usage: &llm.Usage{InputTokens: 3}},
		{Type: "boundary", Boundary: &llm.BoundaryMeta{}},
		{Type: "message", Message: nil}, // defensive: nil message skipped
	}
	msgs, total := Messages(recs)
	if len(msgs) != 1 || total.InputTokens != 3 {
		t.Fatalf("Messages should keep only the real message: msgs=%d usage=%+v", len(msgs), total)
	}
}

func TestSessionIDContextRoundTrip(t *testing.T) {
	ctx := WithSessionID(context.Background(), "abc123")
	if got := SessionIDFrom(ctx); got != "abc123" {
		t.Fatalf("SessionIDFrom=%q, want abc123", got)
	}
	if got := SessionIDFrom(context.Background()); got != "" {
		t.Fatalf("empty context should yield \"\", got %q", got)
	}
}

func TestNewIDsAreDistinctAndNonEmpty(t *testing.T) {
	a, b := NewSessionID(), NewSessionID()
	if a == "" || b == "" || a == b {
		t.Fatalf("session ids should be non-empty and distinct: %q %q", a, b)
	}
	if id := NewAgentID(); id == "" || len(id) != 32 { // 16 random bytes hex-encoded
		t.Fatalf("agent id malformed: %q", id)
	}
}

// F395 · 坏行不再致命：跳过并计数，其余记录照常加载。
//
// 修复前本测试断言 `Load` 必须报错。那条契约在生产造成了真实损失：
// `exp14-main` 3598 行里有 1617 行是 NUL 填充（撕裂写/预分配空洞），因为第一行坏
// 就整体 return，自 2026-11-18 起每次恢复都失败，主 agent 全程没有历史上下文。
// 周围记录本来是完好的 —— 一行损坏换来全部历史丢失。
func TestLoadCorruptLineIsSkippedNotFatal(t *testing.T) {
	s := NewStore(t.TempDir())
	path := s.MainPath("sess")
	w := s.NewWriter("sess", "")
	w.RecordMessage(llm.UserText("before"), llm.Usage{})
	if err := appendRaw(path, "{not valid json\n"); err != nil {
		t.Fatalf("setup append: %v", err)
	}
	w2 := s.NewWriter("sess", "")
	w2.RecordMessage(llm.UserText("after"), llm.Usage{})

	recs, skipped, err := s.LoadTolerant(path)
	if err != nil {
		t.Fatalf("坏行不该让整个 Load 失败: %v", err)
	}
	if skipped != 1 {
		t.Fatalf("应恰好跳过 1 行，实际 %d", skipped)
	}
	msgs, _ := Messages(recs)
	if len(msgs) != 2 {
		t.Fatalf("坏行前后的有效记录都应保留，实际 %d 条消息", len(msgs))
	}
	if got := msgs[0].Text(); got != "before" {
		t.Fatalf("第一条消息应为 before，实际 %q", got)
	}
	if got := msgs[1].Text(); got != "after" {
		t.Fatalf("第二条消息应为 after，实际 %q", got)
	}
}

// NUL 填充行（生产实测形态）同样跳过，且不被当成合法记录解释。
func TestLoadNulFilledLineIsSkipped(t *testing.T) {
	s := NewStore(t.TempDir())
	path := s.MainPath("nul")
	w := s.NewWriter("nul", "")
	w.RecordMessage(llm.UserText("real"), llm.Usage{})
	if err := appendRaw(path, strings.Repeat("\x00", 3009)+"\n"); err != nil {
		t.Fatalf("setup append: %v", err)
	}

	recs, skipped, err := s.LoadTolerant(path)
	if err != nil {
		t.Fatalf("NUL 行不该让 Load 失败: %v", err)
	}
	if skipped != 1 {
		t.Fatalf("NUL 行应被跳过并计数，实际 skipped=%d", skipped)
	}
	msgs, _ := Messages(recs)
	if len(msgs) != 1 || msgs[0].Text() != "real" {
		t.Fatalf("有效记录必须保留，实际 %d 条: %v", len(msgs), msgs)
	}
}

// 向后兼容：`Load` 签名不变（内部走 LoadTolerant）。
func TestLoadStillReturnsOnlyRecordsAndError(t *testing.T) {
	s := NewStore(t.TempDir())
	path := s.MainPath("compat")
	w := s.NewWriter("compat", "")
	w.RecordMessage(llm.UserText("x"), llm.Usage{})

	recs, err := s.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("应加载 1 条，实际 %d", len(recs))
	}
}

// appendRaw appends a raw line to a transcript file for corruption testing.
func appendRaw(path, line string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(line)
	return err
}

// A transcript that cannot be appended to must ANNOUNCE it. Otherwise a full
// disk silently freezes the JSONL — the audit trail just stops growing — and no
// operator or log ever learns that the session stopped being recorded.
//
// The failure is induced deterministically: the transcript path is occupied by a
// directory, so os.OpenFile fails with EISDIR on every platform (the more obvious
// "read-only directory" trick does not deny writes under root or on Windows).
func TestWriteFailureIsReported(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	// Occupy the main-session filename with a directory.
	blocked := filepath.Join(dir, "sess.jsonl")
	if err := os.MkdirAll(blocked, 0o755); err != nil {
		t.Fatal(err)
	}

	// Capture the standard logger, which is the default announcement channel.
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)

	w := store.NewWriter("sess", "")
	w.RecordMessage(llm.UserText("hi"), llm.Usage{})
	w.RecordMessage(llm.UserText("again"), llm.Usage{})

	if w.Err() == nil {
		t.Fatal("Err() must retain the append failure")
	}
	if !strings.Contains(buf.String(), "AUDIT TRAIL HALTED") {
		t.Fatalf("the first write failure must be announced, log=%q", buf.String())
	}
	// Exactly one announcement: a per-record log would be a storm on a full disk.
	if n := strings.Count(buf.String(), "AUDIT TRAIL HALTED"); n != 1 {
		t.Fatalf("want exactly 1 announcement for 2 failed writes, got %d: %q", n, buf.String())
	}
}

// A host that supplies OnWarn routes the alert itself (and the default logger
// stays quiet), so the message can reach real monitoring instead of stderr.
func TestWriteFailureUsesOnWarnHook(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	if err := os.MkdirAll(store.MainPath("sess"), 0o755); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)

	var got []error
	w := store.NewWriter("sess", "")
	w.OnWarn(func(err error) { got = append(got, err) })
	w.RecordMessage(llm.UserText("hi"), llm.Usage{})
	w.RecordMessage(llm.UserText("again"), llm.Usage{})

	if len(got) != 1 {
		t.Fatalf("OnWarn calls=%d, want 1", len(got))
	}
	if !strings.Contains(got[0].Error(), "sess.jsonl") {
		t.Fatalf("hook error should identify the failing path: %v", got[0])
	}
	if strings.Contains(buf.String(), "AUDIT TRAIL HALTED") {
		t.Fatalf("hook must replace the default log, got %q", buf.String())
	}
}

// The successful path stays byte-for-byte what it was: no warning is emitted and
// Err stays nil.
func TestSuccessfulWriteIsSilent(t *testing.T) {
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)

	s := NewStore(t.TempDir())
	w := s.NewWriter("sess", "")
	w.RecordMessage(llm.UserText("hi"), llm.Usage{})
	if err := w.Err(); err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("a healthy transcript must not log anything, got %q", buf.String())
	}
}
