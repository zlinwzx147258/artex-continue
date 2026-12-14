package llmrec

// F26 regression guards (llmrec package). Each test names the OCR finding it pins.

import (
	"context"
	"iter"
	"os"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
	"github.com/google/uuid"
)

// deltaStreamProvider emits a second text delta after the first, so a consumer
// that stops early leaves the stream truncated with a LIVE context.
type deltaStreamProvider struct{}

func (deltaStreamProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		if !yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "first"}, nil) {
			return
		}
		if !yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "second"}, nil) {
			return
		}
		yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
	}
}

func (deltaStreamProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("done")}},
		"stop", llm.Usage{}, nil
}

// TestRecordWithNilPGDoesNotPanic pins OCR 63: record dereferenced r.pg while
// recordUsage nil-guarded the same field, so Wrap(..., nil, ...) with recording
// enabled panicked from the stream's defer — on the iterator's return path, where
// the caller cannot recover it and the worker dies.
func TestRecordWithNilPGDoesNotPanic(t *testing.T) {
	rec := Wrap(deltaStreamProvider{}, nil, "model", "profile", "", "", func() bool { return true })
	for range rec.Stream(context.Background(), llm.CompletionRequest{}) {
		// Drain fully: the recording defer must not panic.
	}
}

// TestStreamTruncatedByConsumerIsNotOK pins OCR 62: when the consumer broke out of
// the iteration but the context was still live, finish(ctx.Err()) filed the
// truncated exchange as status="ok", silently under-counting its tokens.
func TestStreamTruncatedByConsumerIsNotOK(t *testing.T) {
	pg := openMeteringDB(t)
	const lane = "btw-f26-trunc"
	profile := "f26-trunc-" + uuid.NewString()
	defer func() { _, _ = pg.Exec(`DELETE FROM llm_usage WHERE profile_name=$1`, profile) }()

	// CheckedContext is NOT cancelled: only the consumer stops.
	ctx := transcript.WithSessionID(context.Background(), "exp0-"+lane)
	ctx = WithWorker(ctx, lane)
	rec := Wrap(deltaStreamProvider{}, pg, "fixture", profile, "", "", func() bool { return false })
	for ev, err := range rec.Stream(ctx, llm.CompletionRequest{}) {
		if err != nil {
			t.Fatal(err)
		}
		if ev.Type == llm.SETextDelta {
			break // consumer exits early; context remains live
		}
	}

	status := meteredStatus(t, pg, profile)
	if status == "ok" {
		t.Errorf("consumer-truncated stream was filed as %q; want a non-ok status", status)
	}
}

// TestStreamCompletedFullyIsOK is the control: a stream drained to the end must
// still record "ok", so the truncation check does not over-trigger.
func TestStreamCompletedFullyIsOK(t *testing.T) {
	pg := openMeteringDB(t)
	const lane = "btw-f26-complete"
	profile := "f26-complete-" + uuid.NewString()
	defer func() { _, _ = pg.Exec(`DELETE FROM llm_usage WHERE profile_name=$1`, profile) }()

	ctx := transcript.WithSessionID(context.Background(), "exp0-"+lane)
	ctx = WithWorker(ctx, lane)
	rec := Wrap(deltaStreamProvider{}, pg, "fixture", profile, "", "", func() bool { return false })
	for range rec.Stream(ctx, llm.CompletionRequest{}) {
	}

	if status := meteredStatus(t, pg, profile); status != "ok" {
		t.Errorf("fully drained stream status = %q, want ok", status)
	}
}

// R95: 本包只认 ARTEX_PG_DSN（见 testmain_test.go 的说明：回退到 config.json
// 会把测试指向生产库），代价是「只按文档设了 ARTEX_CONFIG」时这里的 PG 用例
// 静默 SKIP。计数让 TestMain 能把这一条打进 go test 的汇总输出。
var f26SkipCounter atomic.Int64

func openMeteringDB(t *testing.T) *db.DB {
	t.Helper()
	dsn := os.Getenv("ARTEX_PG_DSN")
	if dsn == "" {
		f26SkipCounter.Add(1)
		t.Skip("requires isolated ARTEX_PG_DSN")
	}
	// Open waits on the schema-migration advisory lock, so a concurrent suite (or a
	// restarting server) makes this fail with a lock timeout rather than a bad
	// assertion. Skip on that: it says nothing about the behavior under test.
	pg, err := db.Open(dsn)
	if err != nil {
		t.Skipf("postgres unavailable (%v) - skipping", err)
	}
	t.Cleanup(func() { pg.Close() })
	return pg
}

func meteredStatus(t *testing.T, pg *db.DB, profile string) string {
	t.Helper()
	var status string
	if err := pg.QueryRow(`SELECT max(status) FROM llm_usage WHERE profile_name=$1`, profile).Scan(&status); err != nil {
		t.Fatalf("read metering row: %v", err)
	}
	return status
}
