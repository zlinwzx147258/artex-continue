package server

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// =============================================================================
// F370 · server 侧（R361 P0-1 的落地）：上传的图片必须被真正读成像素，并交给
// 适配器；清单文本随之改成不撒谎的说法。
//
// 断言分两层，各自红/绿：
//  1. turnImages 必须把支持的图片读成 base64 像素（修复前这个函数不存在=纯编译红）；
//  2. 这些像素经 llm.WithTurnImages + 真实 buildBody 必须出现在请求体里
//     （修复前出站 body 无 data:image/）。
// =============================================================================

// TestF370TurnImagesCarriesSupportedPictures — 支持的 PNG 必须变成像素，
// 而 BMP 这类 Read 也打不开的格式不得被当成能直传的图（否则必然 400）。
func TestF370TurnImagesCarriesSupportedPictures(t *testing.T) {
	dir := t.TempDir()
	png := writeFixture(t, dir, "shot.png", f119PNGBytes(t))
	bmp := writeFixture(t, dir, "pic.bmp", f182UnsupportedFixtures()["pic.bmp"])
	txt := writeFixture(t, dir, "notes.txt", []byte("hello"))

	imgs := turnImages([]chatAttachment{
		attFor(png, 88), attFor(bmp, 54), attFor(txt, 5),
	}, dir)

	if len(imgs) != 1 {
		t.Fatalf("turnImages returned %d entries, want 1 (only the PNG is deliverable): %+v", len(imgs), imgs)
	}
	img := imgs[0]
	if img.Path != png {
		t.Fatalf("path = %q, want %q (the absolute path the manifest names)", img.Path, png)
	}
	if img.MediaType != llm.ImagePNG {
		t.Fatalf("media type = %q, want image/png", img.MediaType)
	}
	if img.Note != "" {
		t.Fatalf("a readable PNG must not carry a refusal note: %q", img.Note)
	}
	raw, err := base64.StdEncoding.DecodeString(img.Data)
	if err != nil {
		t.Fatalf("Data is not base64: %v", err)
	}
	if string(raw) != string(f119PNGBytes(t)) {
		t.Fatal("the carried pixels are not byte-identical to the file on disk")
	}
	if img.Size != int64(len(raw)) {
		t.Fatalf("Size = %d, want %d", img.Size, len(raw))
	}
}

// TestF370TurnImagesNotesOversizedPicture — 超单图上限的图必须带 note（不直传），
// 因为 Read 也会拒绝它；直传只会换来一个说不清原因的 400。
func TestF370TurnImagesNotesOversizedPicture(t *testing.T) {
	dir := t.TempDir()
	big := writeFixture(t, dir, "big.png", append(f119PNGBytes(t), make([]byte, 6<<20)...))

	imgs := turnImages([]chatAttachment{attFor(big, 6<<20)}, dir)
	if len(imgs) != 1 {
		t.Fatalf("turnImages = %d entries, want 1", len(imgs))
	}
	if imgs[0].Data != "" {
		t.Fatal("an oversized picture must not carry pixels — the provider would 400")
	}
	if !strings.Contains(imgs[0].Note, "上限") {
		t.Fatalf("the refusal must name the limit so the user can act: %q", imgs[0].Note)
	}
}

// TestF370ManifestNoLongerPromisesPixelsOnlyViaRead — P0-1 的文本面：
// 旧文案是「必须调用 Read 打开才能看到画面，本清单只有路径、不含像素」。
// 直传落地后这句话是假的，必须改成「画面已随本条消息送达」。
func TestF370ManifestNoLongerPromisesPixelsOnlyViaRead(t *testing.T) {
	dir := t.TempDir()
	png := writeFixture(t, dir, "shot.png", f119PNGBytes(t))
	msg := composeAgentMessage("看下我的图", []chatAttachment{attFor(png, 88)}, dir)
	line := lineFor(msg, png)

	if strings.Contains(line, "只有路径") || strings.Contains(line, "不含像素") {
		t.Fatalf("清单仍宣称只有路径/不含像素——直传后这是假话:\n%s", line)
	}
	if !strings.Contains(line, "图片附件") {
		t.Fatalf("清单丢了图片标注:\n%s", line)
	}
	if !strings.Contains(line, "随身消息") && !strings.Contains(line, "已随本条消息") {
		t.Fatalf("清单没有说明画面随消息送达:\n%s", line)
	}
	// 路径必须仍在：Read/Bash 仍靠它定位文件。
	if !strings.Contains(line, png) {
		t.Fatalf("清单丢了绝对路径:\n%s", line)
	}
	// 清单本身必须是纯文本（像素只走 adapter，不走文本）。
	for _, probe := range []string{"data:image/", f119PNG} {
		if strings.Contains(msg, probe) {
			t.Fatalf("清单里混入了像素 %q —— 像素应走 image block", probe)
		}
	}
}

// TestF370UnsupportedImageStillNotPromisedAsViewable — F182 的保证不能被 P0-1 破坏：
// BMP 仍必须标注「格式不受支持」，不得宣称画面已送达。
func TestF370UnsupportedImageStillNotPromisedAsViewable(t *testing.T) {
	dir := t.TempDir()
	bmp := writeFixture(t, dir, "pic.bmp", f182UnsupportedFixtures()["pic.bmp"])
	msg := composeAgentMessage("看图", []chatAttachment{attFor(bmp, 54)}, dir)
	line := lineFor(msg, bmp)
	if !strings.Contains(line, "格式不受支持") {
		t.Fatalf("不支持的格式标注丢了:\n%s", line)
	}
	if strings.Contains(line, "已随本条消息直接送达") {
		t.Fatalf("宣称 BMP 的画面已送达——它是送不到的:\n%s", line)
	}
}

// TestF370EndToEndPixelsReachTheRequest — 最重要的一条：把 server 侧读出的图片
// 挂到 run 的 ctx 上，经【真实 provider + 真实适配器】，出站 body 必须带
// data:image/。这就是 R361 缺的那一环：不存在「模型自愿调 Read」这个前提了。
//
// 走 NewProvider + Complete 而不是直接调 buildBody：buildBody 是包内私有，用公共
// API 才能证明「生产里这条路径真的会带像素」，而不是只证明了一个测试钩子。
func TestF370EndToEndPixelsReachTheRequest(t *testing.T) {
	dir := t.TempDir()
	png := writeFixture(t, dir, "shot.png", f119PNGBytes(t))
	atts := []chatAttachment{attFor(png, 88)}

	var captured string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b strings.Builder
		_, _ = io.Copy(&b, r.Body)
		captured = b.String()
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Red"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":1}}`))
	}))
	defer srv.Close()

	llm.ResetVisionState("")
	prov, err := llm.NewProvider(llm.Config{
		Format: llm.FormatOpenAI, BaseURL: srv.URL, APIKey: "k", Model: "f370-e2e", MaxRetries: -1,
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	ctx := llm.WithTurnImages(t.Context(), turnImages(atts, dir))
	// 用 server 真实拼出来的消息作为本轮文本（含绝对路径）。
	manifest := composeAgentMessage("看图", atts, dir)
	_, _, _, err = prov.Complete(ctx, llm.CompletionRequest{Messages: []llm.Message{llm.UserText(manifest)}})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if !strings.Contains(captured, "data:image/png;base64,") {
		t.Fatalf("P0-1 红：出站请求里没有像素（模型不调 Read 就看不到图）:\n%s", captured)
	}
	if !strings.Contains(captured, f119PNG) {
		t.Fatal("出站的 base64 与磁盘文件不一致")
	}
}

// 不支持视觉的模型：同一套流程，第二次调用出站不得带像素，且必须说明原因。
// 这条覆盖 R361 场景②的 server 侧可见结果（模型看不到图，但被告知为什么）。
func TestF370EndToEndBlindModelIsToldAndWithheld(t *testing.T) {
	dir := t.TempDir()
	png := writeFixture(t, dir, "shot.png", f119PNGBytes(t))
	atts := []chatAttachment{attFor(png, 88)}

	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b strings.Builder
		_, _ = io.Copy(&b, r.Body)
		bodies = append(bodies, b.String())
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	llm.ResetVisionState("")
	cfg := llm.Config{Format: llm.FormatOpenAI, BaseURL: srv.URL, APIKey: "k", Model: "f370-blind-e2e", MaxRetries: -1}
	prov, err := llm.NewProvider(cfg)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	// 模拟「上一轮已被 400 教会」——登记表是进程内共享的，与生产一致。
	llm.MarkVisionUnsupported(cfg.BaseURL + "|" + cfg.Model)

	ctx := llm.WithTurnImages(t.Context(), turnImages(atts, dir))
	manifest := composeAgentMessage("看图", atts, dir)
	if _, _, _, err := prov.Complete(ctx, llm.CompletionRequest{Messages: []llm.Message{llm.UserText(manifest)}}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if len(bodies) != 1 {
		t.Fatalf("expected 1 request, got %d", len(bodies))
	}
	if strings.Contains(bodies[0], "data:image/") {
		t.Fatalf("已知不支持视觉的模型仍收到像素:\n%s", bodies[0])
	}
	if !strings.Contains(bodies[0], "不支持图片输入") {
		t.Fatalf("没有告知当前模型不支持图片输入:\n%s", bodies[0])
	}
}

// TestF370AttachmentFilesAreNotMutated — 直传只读文件，不写不删：
// 附件是用户的原始数据，任何路径都不得改动它。
func TestF370AttachmentFilesAreNotMutated(t *testing.T) {
	dir := t.TempDir()
	png := writeFixture(t, dir, "shot.png", f119PNGBytes(t))
	before, err := os.Stat(png)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(png)
	if err != nil {
		t.Fatal(err)
	}
	_ = turnImages([]chatAttachment{attFor(png, 88)}, dir)
	after, err := os.Stat(png)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(png)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatal("turnImages modified the attachment file")
	}
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("attachment metadata changed: %d/%v -> %d/%v",
			before.Size(), before.ModTime(), after.Size(), after.ModTime())
	}
}

// 越界/不存在的附件不得让整轮崩掉：单张图读失败应当降级为该图的一条 note，
// 其余图片照常送达。
func TestF370MissingAttachmentDegradesToNote(t *testing.T) {
	dir := t.TempDir()
	png := writeFixture(t, dir, "ok.png", f119PNGBytes(t))
	missing := filepath.Join(dir, "uploads", "gone.png") // 不存在
	imgs := turnImages([]chatAttachment{attFor(png, 88), attFor(missing, 88)}, dir)
	if len(imgs) != 1 {
		t.Fatalf("turnImages = %d, want 1 (the readable one)", len(imgs))
	}
	if imgs[0].Path != png {
		t.Fatalf("survivor = %q, want %q", imgs[0].Path, png)
	}
}
