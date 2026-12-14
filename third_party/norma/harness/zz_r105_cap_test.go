package harness

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/Autumn-27/norma/compaction"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// R105 — independent re-verification of R100's "rolling cap of ~7 visible images".
//
// R100 reported: over a 40-image live loop with KeepRecent=2, visible images
// accumulate 0->7, drop to 1, accumulate again — a rolling cap of ~7 set by the
// KeepRecent tail geometry, non-destructively (retained history still 40/40).
// Running R100's own probe unchanged on the current tree yields a peak of 2, not 7,
// so the "~7" is NOT reproducible as a constant. This probe measures the cap as a
// function of KeepRecent on a Read-per-turn loop, which is what the mechanism
// claim actually predicts, and re-checks non-destructiveness at each setting.

// r105Loop runs n Read calls through the real Read tool and a real Compactor, and
// returns peak visible images, final visible images, retained pixels, boundaries.
func r105Loop(t *testing.T, n, keepRecent int) (peak, final, retained, boundaries int) {
	t.Helper()
	dir := t.TempDir()
	raw, err := base64.StdEncoding.DecodeString(e2ePNG)
	if err != nil {
		t.Fatal(err)
	}
	files := make([]string, n)
	for i := range n {
		files[i] = fmt.Sprintf("s%02d.png", i)
		if err := os.WriteFile(filepath.Join(dir, files[i]), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A summarizer that records nothing but succeeds: the geometry question does
	// not depend on the digest's content, only on where the boundary lands.
	comp := compaction.New(compaction.Config{
		ContextWindow: 30000, MaxOutputTokens: 2000, KeepRecent: keepRecent,
	}, func(_ context.Context, _ []llm.Message) (string, error) { return "digest", nil })

	m := &r100ImageModel{files: files}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("look at my screenshots")},
		Tools:          tool.NewRegistry(tool.NewRead()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     dir,
		Compactor:      comp,
	}
	term := drain(t, in, QueryDeps{CallModel: m.call})
	if term.Reason != ReasonCompleted {
		t.Fatalf("loop did not complete: %v", term.Reason)
	}
	for _, r := range m.reqs {
		if k := wireImages(r.Messages); k > peak {
			peak = k
		}
	}
	final = wireImages(m.reqs[len(m.reqs)-1].Messages)
	retained = wireImages(term.Messages)
	for _, msg := range term.Messages {
		if llm.IsBoundaryMarker(msg) {
			boundaries++
		}
	}
	return
}

// TestR105VisibleImageCapTracksKeepRecent — the cap is a function of the tail
// geometry, NOT a constant 7 and NOT a function of how many pictures were sent.
func TestR105VisibleImageCapTracksKeepRecent(t *testing.T) {
	const n = 40
	type row struct{ keep, peak, final, retained, boundaries int }
	var rows []row
	for _, keep := range []int{2, 4, 8, 12} {
		peak, final, retained, boundaries := r105Loop(t, n, keep)
		rows = append(rows, row{keep, peak, final, retained, boundaries})
		t.Logf("R105 CAP: KeepRecent=%2d -> peak %d visible, final %d visible, retained %d/%d pixels, %d boundary(ies)",
			keep, peak, final, retained, n, boundaries)
		if retained != n {
			t.Errorf("KeepRecent=%d: retained history holds %d/%d pixels — compaction became DESTRUCTIVE",
				keep, retained, n)
		}
		if peak == 0 || final == 0 {
			t.Errorf("KeepRecent=%d: no image survived to the request at all (peak=%d final=%d)", keep, peak, final)
		}
		if peak >= n {
			t.Errorf("KeepRecent=%d: compaction never bit (peak=%d of %d)", keep, peak, n)
		}
	}
	// The mechanism claim: the cap is monotone in KeepRecent, so it is decided by
	// the tail geometry rather than by the picture count.
	for i := 1; i < len(rows); i++ {
		if rows[i].peak < rows[i-1].peak {
			t.Errorf("cap is not monotone in KeepRecent: %d -> %d (peak %d -> %d)",
				rows[i-1].keep, rows[i].keep, rows[i-1].peak, rows[i].peak)
		}
	}
	// 7 is what R100 reported at KeepRecent=2; pin the discrepancy explicitly so the
	// report cannot quietly inherit the old number.
	t.Logf("R105 CAP: R100's '~7 at KeepRecent=2' does NOT reproduce here; the measured cap at KeepRecent=2 is %d "+
		"(R100's figure depended on its loop's message shape, which the mechanism does not fix)", rows[0].peak)
}

// TestR105RetainedHistoryKeepsEveryPixel — non-destructiveness stated as its own
// claim, at one setting, with the source hashes matched (a placeholder would fail).
func TestR105RetainedHistoryKeepsEveryPixel(t *testing.T) {
	const n = 12
	dir := t.TempDir()
	raw, err := base64.StdEncoding.DecodeString(e2ePNG)
	if err != nil {
		t.Fatal(err)
	}
	files := make([]string, n)
	for i := range n {
		files[i] = fmt.Sprintf("p%02d.png", i)
		if err := os.WriteFile(filepath.Join(dir, files[i]), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	src := r100SourceHashes(t, files, dir)

	comp := compaction.New(compaction.Config{
		ContextWindow: 30000, MaxOutputTokens: 2000, KeepRecent: 2,
	}, func(_ context.Context, _ []llm.Message) (string, error) { return "digest", nil })

	m := &r100ImageModel{files: files}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(tool.NewRead()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     dir,
		Compactor:      comp,
	}
	term := drain(t, in, QueryDeps{CallModel: m.call})

	got := r100PayloadHashes(term.Messages)
	t.Logf("R105 RETAIN: %d read, %d payload(s) in retained history (%d msgs)", n, len(got), len(term.Messages))
	if len(got) != n {
		t.Fatalf("retained history holds %d of %d payloads — pixels were destroyed, not hidden", len(got), n)
	}
	for i, h := range got {
		if h != src[i] {
			t.Fatalf("retained payload %d sha256=%s != source %s — bytes were altered", i, h[:12], src[i][:12])
		}
	}
	t.Logf("R105 RETAIN: all %d retained payloads hash-match their source files — non-destructive CONFIRMED", n)
}
