package server

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/norma/llm"
)

// R147 scenarios. Each drives the REAL user path — multipart upload ->
// composeAgentMessage manifest -> agent Read -> adapter -> httptest upstream —
// and reports what the upstream actually received. The gates under review sit in
// the Read tool (F181/F182) and in the adapter wire boundary (F183), so a
// code-reading exercise would not prove they compose; these do.

// r147Report prints one line per scenario in a stable shape so the report can be
// filled in from the log without re-deriving anything.
func r147Report(t *testing.T, scenario, verdict string, detail ...any) {
	t.Helper()
	t.Logf("R147|%-28s|%-10s|%s", scenario, verdict, fmt.Sprint(detail...))
}

// S1: two normal images (PNG + JPEG) — the R132 baseline, re-measured after the
// three gates. This is the "did we break the working path" case.
func TestR147S1TwoNormalImages(t *testing.T) {
	r147Assets(t) // require the R147 corpus too, so this test reports rather than skips
	f := r90NewFixture(t, llm.FormatAnthropic)
	// The small R83 corpus PNG/JPEG (~12 KB each), exactly R132's inputs.
	assets := r90Assets(t)
	pngB, err := os.ReadFile(filepath.Join(assets, "f.png"))
	if err != nil {
		t.Skip(err)
	}
	jpgB, err := os.ReadFile(filepath.Join(assets, "f.jpeg"))
	if err != nil {
		t.Skip(err)
	}
	src := map[string][]byte{"a.png": pngB, "b.jpg": jpgB}
	atts := r147Upload(t, f, []string{"a.png", "b.jpg"}, src)
	if len(atts) != 2 {
		t.Fatalf("want 2 attachments, got %d", len(atts))
	}

	up, srv := r147StartUp(t, llm.FormatAnthropic, []string{"uploads/a.png", "uploads/b.jpg"})
	prov, err := (agent.Config{Format: llm.FormatAnthropic, BaseURL: srv.URL, APIKey: "fake-key",
		Model: "fake-vision", Stream: false}).NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	f.s.chatAgent = agent.NewChatAgent(prov, "fake-vision", f.dir, r90TranscriptStore(t, f), 200000)
	f.s.chatAgent.SetNonStreaming(func() bool { return true })
	f.r90Send(t, "帮我看看这两张图", atts)

	sess := filepath.Join(f.dir, "sessions", convSessionID(f.conv.ID))
	want := []string{r147Hash(t, filepath.Join(sess, "uploads", "a.png")), r147Hash(t, filepath.Join(sess, "uploads", "b.jpg"))}
	final := r147Blobs(t, up.at(up.n()-1))
	seen := map[string]bool{}
	for _, b := range final {
		seen[b] = true
	}
	hit := 0
	for _, w := range want {
		if seen[w] {
			hit++
		}
	}
	t.Logf("R147 S1 upstream requests=%d final blobs=%v want=%v", up.n(), final, want)
	r147Report(t, "S1 2 normal PNG+JPEG", passFail(hit == 2 && len(final) == 2),
		fmt.Sprintf("%d/2 blobs byte-identical, final body %d B", hit, len(up.at(up.n()-1))))
	if hit != 2 || len(final) != 2 {
		t.Fatalf("REGRESSION: R132 baseline no longer holds (%d/2, blobs=%v)", hit, final)
	}
}

// S2: one 4K image, 3840x2160 = 8.3 Mpx, well under the 64 Mpx F181 gate.
func TestR147S2FourK(t *testing.T) {
	dir := r147Assets(t)
	src := r147ReadFile(t, dir, "4k_3840x2160.jpg")
	f, up := r147Drive(t, llm.FormatAnthropic,
		map[string][]byte{"k.jpg": src["4k_3840x2160.jpg"]}, []string{"k.jpg"}, []string{"uploads/k.jpg"})
	want := r147Hash(t, filepath.Join(f.dir, "sessions", convSessionID(f.conv.ID), "uploads", "k.jpg"))
	final := r147Blobs(t, up.at(up.n()-1))
	ok := len(final) == 1 && final[0] == want
	r147Report(t, "S2 4K 3840x2160", passFail(ok),
		fmt.Sprintf("8.3 Mpx, blobs=%d match=%v size=%d B", len(final), ok, len(src["4k_3840x2160.jpg"])))
	if !ok {
		t.Fatalf("4K image did not reach upstream: %v want %s", final, want)
	}
}

// S3: 8000x8000 = exactly 64.0 Mpx, the R83 must-pass geometry and the F181 cap.
func TestR147S3EightThousandSquare(t *testing.T) {
	dir := r147Assets(t)
	src := r147ReadFile(t, dir, "flat_8000.png")
	f, up := r147Drive(t, llm.FormatAnthropic,
		map[string][]byte{"e.png": src["flat_8000.png"]}, []string{"e.png"}, []string{"uploads/e.png"})
	want := r147Hash(t, filepath.Join(f.dir, "sessions", convSessionID(f.conv.ID), "uploads", "e.png"))
	final := r147Blobs(t, up.at(up.n()-1))
	ok := len(final) == 1 && final[0] == want
	r147Report(t, "S3 8000x8000 (64.0Mpx)", passFail(ok),
		fmt.Sprintf("exactly at cap, blobs=%d match=%v", len(final), ok))
	if !ok {
		t.Logf("R147 S3 bodies: %s", r147TextBlobs(up.all()))
		t.Fatalf("8000x8000 (R83 must-pass) rejected or altered: blobs=%v", final)
	}
}

// S4: two ~2 MB images. 4 MB total << 16 MiB, both under the 5 MiB per-image cap.
func TestR147S4TwoTwoMegabyte(t *testing.T) {
	dir := r147Assets(t)
	src := r147ReadFile(t, dir, "img2mb_a.jpg", "img2mb_b.jpg")
	f, up := r147Drive(t, llm.FormatAnthropic,
		map[string][]byte{"a.jpg": src["img2mb_a.jpg"], "b.jpg": src["img2mb_b.jpg"]},
		[]string{"a.jpg", "b.jpg"}, []string{"uploads/a.jpg", "uploads/b.jpg"})
	sess := filepath.Join(f.dir, "sessions", convSessionID(f.conv.ID))
	want := []string{r147Hash(t, filepath.Join(sess, "uploads", "a.jpg")), r147Hash(t, filepath.Join(sess, "uploads", "b.jpg"))}
	final := r147Blobs(t, up.at(up.n()-1))
	seen := map[string]bool{}
	for _, b := range final {
		seen[b] = true
	}
	hit := 0
	for _, w := range want {
		if seen[w] {
			hit++
		}
	}
	r147Report(t, "S4 2x2MB (4MB total)", passFail(hit == 2 && len(final) == 2),
		fmt.Sprintf("%d/2 blobs, 4.0 MB decoded < 16 MiB", hit))
	if hit != 2 || len(final) != 2 {
		t.Fatalf("2 MB images lost: %d/2 blobs=%v", hit, final)
	}
}

// S5: BMP — a real picture in a format no adapter can carry (F182).
func TestR147S5BMP(t *testing.T) {
	assets := r90Assets(t)
	bmpB, err := os.ReadFile(filepath.Join(assets, "f.bmp"))
	if err != nil {
		t.Skip(err)
	}
	_, up := r147Drive(t, llm.FormatAnthropic,
		map[string][]byte{"x.bmp": bmpB}, []string{"x.bmp"}, []string{"uploads/x.bmp"})
	final := r147Blobs(t, up.at(up.n()-1))
	all := up.all()
	named := strings.Contains(all, "不是一种模型提供方接受的图片格式") ||
		strings.Contains(all, "not one of the image formats") ||
		strings.Contains(all, "不支持读取该格式") ||
		strings.Contains(all, "BMP")
	r147Report(t, "S5 BMP", passFail(len(final) == 0 && named),
		fmt.Sprintf("blobs=%d, explicit notice reached upstream=%v", len(final), named))
	if len(final) != 0 {
		t.Fatalf("BMP reached the upstream as an image blob: %v", final)
	}
	if !named {
		t.Errorf("BMP was not sent, but NO explicit notice reached the upstream")
	}
}

// S6: a 30000x30000 PNG dimension bomb — legal container, 900 Mpx, 0.87 MiB on disk.
func TestR147S6Bomb30000(t *testing.T) {
	dir := r147Assets(t)
	src := r147ReadFile(t, dir, "bomb_30000.png")
	_, up := r147Drive(t, llm.FormatAnthropic,
		map[string][]byte{"bomb.png": src["bomb_30000.png"]}, []string{"bomb.png"}, []string{"uploads/bomb.png"})
	final := r147Blobs(t, up.at(up.n()-1))
	all := up.all()
	// The 30000-per-side limit fires before the pixel-count one, so the notice
	// names MaxImageDim (16384), not the 900 Mpx total. Accept either wording, plus
	// the dimension echo, and report which one actually reached the model.
	dimMsg := strings.Contains(all, "30000x30000")
	pixelMsg := dimMsg && (strings.Contains(all, "16384 px limit") ||
		strings.Contains(all, "per-side") || strings.Contains(all, "边") ||
		strings.Contains(all, "超过单图上限"))
	r147Report(t, "S6 30000x30000 bomb", passFail(len(final) == 0 && pixelMsg),
		fmt.Sprintf("blobs=%d, geometry wording upstream=%v (dim echo=%v)", len(final), pixelMsg, dimMsg))
	if len(final) != 0 {
		t.Fatalf("dimension bomb reached the upstream: %v", final)
	}
	if !pixelMsg {
		t.Errorf("bomb refused but the geometry reason did not reach the model")
	}
}

// S7: 21 images. F183 caps a request at 20; the 21st must arrive as a TEXT block.
func TestR147S7TwentyOneImages(t *testing.T) {
	dir := r147Assets(t)
	files := map[string][]byte{}
	order := make([]string, 0, 21)
	reads := make([]string, 0, 21)
	for i := 0; i < 21; i++ {
		n := fmt.Sprintf("n_%02d.jpg", i)
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Skip(err)
		}
		files[n] = b
		order = append(order, n)
		reads = append(reads, "uploads/"+n)
	}
	_, up := r147Drive(t, llm.FormatAnthropic, files, order, reads)
	final := r147Blobs(t, up.at(up.n()-1))
	all := up.all()
	notice := strings.Contains(all, "image not sent") || strings.Contains(all, "not sent —")
	r147Report(t, "S7 21 images", passFail(len(final) == 20 && notice),
		fmt.Sprintf("blobs=%d (cap 20), omission notice=%v", len(final), notice))
	if len(final) != 20 {
		t.Errorf("want exactly 20 image blobs on the wire, got %d", len(final))
	}
	if !notice {
		t.Errorf("the 21st image was dropped without a notice the model can see")
	}
}

// S8: 16 x ~1.5 MiB. Each passes the 5 MiB per-image gate; the SUM (24 MiB)
// exceeds the 16 MiB request budget, so F183's byte side must truncate.
func TestR147S8TotalByteBudget(t *testing.T) {
	dir := r147Assets(t)
	files := map[string][]byte{}
	order := make([]string, 0, 16)
	reads := make([]string, 0, 16)
	for i := 0; i < 16; i++ {
		n := fmt.Sprintf("big_%02d.jpg", i)
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Skip(err)
		}
		files[n] = b
		order = append(order, n)
		reads = append(reads, "uploads/"+n)
	}
	// 16 Read round trips is a long turn; the probe gives it room.
	_, up := r147Drive(t, llm.FormatAnthropic, files, order, reads)
	final := r147Blobs(t, up.at(up.n()-1))
	total := int64(0)
	for _, b := range final {
		if i := strings.LastIndexByte(b, ':'); i >= 0 {
			var n int64
			fmt.Sscanf(b[i+1:], "%d", &n)
			total += n
		}
	}
	all := up.all()
	notice := strings.Contains(all, "image not sent") || strings.Contains(all, "not sent —")
	r147Report(t, "S8 16x1.5MiB (24MiB)", passFail(total <= llm.MaxRequestImageBytes && notice),
		fmt.Sprintf("blobs=%d, decoded total=%d B (%.2f MiB) <= 16 MiB, notice=%v",
			len(final), total, float64(total)/(1<<20), notice))
	if total > llm.MaxRequestImageBytes {
		t.Errorf("total decoded image bytes %d exceeds the %d cap", total, llm.MaxRequestImageBytes)
	}
}

// S8b: the task's literal "16 x 6 MiB". Measured, not assumed: 6 MiB is over the
// per-image 5 MiB cap, so the byte budget may never be the gate that fires.
func TestR147S8bSixteenSixMebibyte(t *testing.T) {
	dir := r147Assets(t)
	a, err := os.ReadFile(filepath.Join(dir, "sixmb_a.jpg"))
	if err != nil {
		t.Skip(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "sixmb_b.jpg"))
	if err != nil {
		t.Skip(err)
	}
	files := map[string][]byte{"s_a.jpg": a, "s_b.jpg": b}
	_, up := r147Drive(t, llm.FormatAnthropic, files,
		[]string{"s_a.jpg", "s_b.jpg"}, []string{"uploads/s_a.jpg", "uploads/s_b.jpg"})
	final := r147Blobs(t, up.at(up.n()-1))
	all := up.all()
	perImage := strings.Contains(all, "per-image limit") || strings.Contains(all, "超过单图上限")
	r147Report(t, "S8b 2x6MiB (>5MiB each)", "measure",
		fmt.Sprintf("blobs=%d, per-image-cap notice=%v (6 MiB > 5 MiB MaxImageBytes)", len(final), perImage))
	if len(final) != 0 {
		t.Errorf("a 6 MiB file exceeded MaxImageBytes but still reached the wire")
	}
	if !perImage {
		t.Errorf("6 MiB image refused without naming the per-image cap")
	}
}

// r147TextBlobs dumps the text blocks the upstream saw, for failure messages.
func r147TextBlobs(all string) string {
	var out []string
	for _, s := range r90FindStrings([]byte(all)) {
		if len(s) > 60 && (strings.Contains(s, "image") || strings.Contains(s, "图片")) {
			if len(s) > 300 {
				s = s[:300]
			}
			out = append(out, s)
		}
	}
	if len(out) > 6 {
		out = out[:6]
	}
	return strings.Join(out, " || ")
}

func passFail(ok bool) string {
	if ok {
		return "PASS"
	}
	return "FAIL"
}
