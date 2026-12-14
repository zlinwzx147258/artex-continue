package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// =============================================================================
// F370 · R361 的两个 P0 的红/绿。
//
// P0-2（无视觉能力门控）：全仓无任何 vision 标记，图片无条件送任意模型；
//   生产 5 个 profile 只有 2 个真能看图，换 profile 即 400。
// P0-1（图片只给路径不给像素）：清单是文本，像素能否到达取决于模型自愿调 Read；
//   R65 负控实测「有清单无 Read → 出站零 data:image/」。
//
// 这里的每个用例都能在修复前失败（红），修复后通过（绿）。
// =============================================================================

// f370PNG is a real PNG with a readable header: the pixel gate prices it, and every
// adapter serializes it. tinyPNGB64 (image_openai_test.go) is the repo's shared 1x1
// fixture, so "the picture Read returns" and "the picture the direct path carries"
// are the same bytes in both test suites.
const f370PNG = tinyPNGB64

// f370Cfg 是能力登记表的 key 来源；每个用例用不同的 Model 以免互相污染。
func f370Cfg(model string) Config {
	return Config{Format: FormatOpenAI, BaseURL: "http://f370.test", Model: model}
}

// f370Turn 造一条「用户上传了一张图」的上轮消息：文本里含绝对路径（host 的
// composeAgentMessage 就是这么写的），这正是 applyTurnImages 用来判定「这条请求
// 属于这张图」的依据。
func f370Turn(path string) []Message {
	return []Message{UserText("看图\n\n【用户上传的附件】(绝对路径)：\n- " + path + "（1.2 KB）【图片附件】")}
}

// f370Image 造一个 TurnImage。
func f370Image(path string) TurnImage {
	return TurnImage{Path: path, MediaType: ImagePNG, Data: f370PNG, Size: 88}
}

// -----------------------------------------------------------------------------
// P0-1 红/绿 ④：支持视觉时，像素必须在【第一次请求】里就在，不经 Read。
//
// 修复前（HEAD）：出站 body 无 data:image/ —— 清单只有路径，模型不调 Read 就永远
// 看不到图。修复后：data:image/png;base64,... 直接出现在请求体里。
// -----------------------------------------------------------------------------
func TestF370PixelsTravelWithTheMessage_openai(t *testing.T) {
	ResetVisionState("")
	cfg := f370Cfg("f370-vision-openai")
	ctx := WithTurnImages(context.Background(), []TurnImage{f370Image("/w/uploads/shot.png")})

	p := &openaiProvider{cfg: cfg}
	raw, out, err := p.buildBodyCtx(ctx, CompletionRequest{Messages: f370Turn("/w/uploads/shot.png")}, false)
	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	body := string(raw)
	if !strings.Contains(body, "data:image/png;base64,"+f370PNG) {
		t.Fatalf("P0-1 红：像素没有随消息发送（不经 Read 就到不了模型）:\n%s", body)
	}
	if out.Attached != 1 {
		t.Fatalf("attach outcome says %d images, want 1", out.Attached)
	}
	// 清单还在：路径是 Read/Bash 的入口，也是「哪张图对应哪句话」的依据。
	if !strings.Contains(body, "/w/uploads/shot.png") {
		t.Fatal("the manifest path vanished — the turn no longer says which file this is")
	}
}

// 同一契约必须在三个适配器上都成立：一个只有 openai 生效的修复，会让生产里
// anthropic(p4) 和 openai-responses(p3) 这两条唯一的视觉通路行为不一致。
func TestF370PixelsTravelWithTheMessage_allAdapters(t *testing.T) {
	ResetVisionState("")
	path := "/w/uploads/a.png"
	ctx := WithTurnImages(context.Background(), []TurnImage{f370Image(path)})
	req := CompletionRequest{Messages: f370Turn(path)}

	t.Run("anthropic", func(t *testing.T) {
		p := &anthropicProvider{cfg: f370Cfg("f370-a-anthropic")}
		raw, out, err := p.buildBodyCtx(ctx, req, false)
		if err != nil {
			t.Fatalf("buildBody: %v", err)
		}
		// Anthropic 的 image block 用 source.data，不是 data URI。
		if !strings.Contains(string(raw), f370PNG) {
			t.Fatalf("anthropic 请求里没有图像字节:\n%s", raw)
		}
		if out.Attached != 1 {
			t.Fatalf("attached=%d, want 1", out.Attached)
		}
	})
	t.Run("openai-responses", func(t *testing.T) {
		p := &openaiResponsesProvider{cfg: f370Cfg("f370-a-responses")}
		raw, out, err := p.buildBodyCtx(ctx, req, false)
		if err != nil {
			t.Fatalf("buildBody: %v", err)
		}
		if !strings.Contains(string(raw), "data:image/png;base64,"+f370PNG) {
			t.Fatalf("responses 请求里没有 input_image 数据:\n%s", raw)
		}
		if out.Attached != 1 {
			t.Fatalf("attached=%d, want 1", out.Attached)
		}
	})
}

// -----------------------------------------------------------------------------
// P0-2 红/绿 ②：不支持视觉的模型，第二次请求必须【不送像素】且【明确告知】。
//
// 修复前（HEAD）：无条件送图 → 每个图片轮都 400，用户只看到「模型出错」。
// 修复后：记住 unsupported → 请求体里没有 data:image/，但有一段话说明当前模型
// 不支持图片输入，并给出「换模型」的出路。沉默才是缺陷。
// -----------------------------------------------------------------------------
func TestF370UnsupportedModelWithholdsPixelsAndSaysWhy(t *testing.T) {
	ResetVisionState("")
	cfg := f370Cfg("f370-blind")
	path := "/w/uploads/shot.png"
	MarkVisionUnsupported(VisionKey(cfg)) // 上一轮已经被 400 教会了

	ctx := WithTurnImages(context.Background(), []TurnImage{f370Image(path)})
	p := &openaiProvider{cfg: cfg}
	raw, out, err := p.buildBodyCtx(ctx, CompletionRequest{Messages: f370Turn(path)}, false)
	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	body := string(raw)
	if strings.Contains(body, "data:image/") {
		t.Fatalf("P0-2 红：已知不支持视觉的模型仍然收到像素（必然 400）:\n%s", body)
	}
	if out.Attached != 0 {
		t.Fatalf("attached=%d, want 0 for a model known to be blind", out.Attached)
	}
	if !strings.Contains(body, "不支持图片输入") {
		t.Fatalf("没有告知模型「图片未送达」——沉默正是 R361 的缺陷:\n%s", body)
	}
	if !strings.Contains(body, "不要描述或猜测画面内容") {
		t.Fatalf("没有阻止模型凭空编造画面内容:\n%s", body)
	}
}

// 未知模型必须【先试】：R361 场景③。把 unknown 当 unsupported 会让进程重启后
// 第一次发图就静默降级，用户永远得不到像素。
func TestF370UnknownModelTriesPixels(t *testing.T) {
	ResetVisionState("")
	cfg := f370Cfg("f370-unknown")
	path := "/w/uploads/u.png"
	if got := VisionStateOf(VisionKey(cfg)); got != VisionUnknown {
		t.Fatalf("fresh key = %q, want %q", got, VisionUnknown)
	}
	ctx := WithTurnImages(context.Background(), []TurnImage{f370Image(path)})
	p := &openaiProvider{cfg: cfg}
	raw, out, err := p.buildBodyCtx(ctx, CompletionRequest{Messages: f370Turn(path)}, false)
	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	if !strings.Contains(string(raw), f370PNG) || out.Attached != 1 {
		t.Fatalf("unknown 必须试直传（attached=%d）:\n%s", out.Attached, raw)
	}
}

// -----------------------------------------------------------------------------
// P0-2 红/绿 ①：真 provider 接受（200）⇒ 记住 supported。用 httptest 走真实的
// Stream 路径，而不是直接调 MarkVisionSupported —— 否则测的是登记表自己。
// -----------------------------------------------------------------------------
func TestF370ProviderAcceptanceMarksSupported(t *testing.T) {
	ResetVisionState("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"Red\"},\"finish_reason\":\"stop\"}]}\n\n"))
		w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	cfg := Config{Format: FormatOpenAI, BaseURL: srv.URL, Model: "f370-live-ok"}
	path := "/w/uploads/ok.png"
	ctx := WithTurnImages(context.Background(), []TurnImage{f370Image(path)})
	p := &openaiProvider{cfg: cfg}

	var got string
	for ev, err := range p.Stream(ctx, CompletionRequest{Messages: f370Turn(path)}) {
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		if ev.Type == SETextDelta {
			got += ev.Text
		}
	}
	if got != "Red" {
		t.Fatalf("answer = %q, want Red", got)
	}
	if s := VisionStateOf(VisionKey(cfg)); s != VisionSupported {
		t.Fatalf("carried pixels + 200 must mark supported, got %q", s)
	}
}

// P0-2 红/绿 ②(端到端)：真 provider 以视觉 400 拒绝 ⇒ 记住 unsupported ⇒
// 第二次请求体里没有像素。这是「第一次试、失败就记住」的完整闭环。
func TestF370VisionRejectionIsLearned(t *testing.T) {
	ResetVisionState("")
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, r.ContentLength)
		r.Body.Read(buf)
		bodies = append(bodies, string(buf))
		w.WriteHeader(400)
		w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"Invalid content type. image_url is only supported by certain models."}}`))
	}))
	defer srv.Close()

	cfg := Config{Format: FormatOpenAI, BaseURL: srv.URL, Model: "f370-live-blind", MaxRetries: -1}
	path := "/w/uploads/x.png"
	p := &openaiProvider{cfg: cfg}

	// 第一次：带像素，被拒。
	ctx := WithTurnImages(context.Background(), []TurnImage{f370Image(path)})
	for _, err := range p.Stream(ctx, CompletionRequest{Messages: f370Turn(path)}) {
		if err != nil {
			break
		}
	}
	if len(bodies) != 1 {
		t.Fatalf("expected exactly 1 attempt (retries disabled), got %d", len(bodies))
	}
	if !strings.Contains(bodies[0], "data:image/") {
		t.Fatalf("first attempt must carry pixels:\n%s", bodies[0])
	}
	if s := VisionStateOf(VisionKey(cfg)); s != VisionUnsupported {
		t.Fatalf("a classified vision 400 must mark unsupported, got %q", s)
	}

	// 第二次：不再带像素，并且明确说明原因。
	bodies = nil
	for _, err := range p.Stream(ctx, CompletionRequest{Messages: f370Turn(path)}) {
		if err != nil {
			break
		}
	}
	if len(bodies) != 1 {
		t.Fatalf("expected 1 attempt on the second turn, got %d", len(bodies))
	}
	if strings.Contains(bodies[1-1], "data:image/") {
		t.Fatalf("second attempt still carried pixels to a known-blind model:\n%s", bodies[0])
	}
	if !strings.Contains(bodies[0], "不支持图片输入") {
		t.Fatalf("second attempt does not tell the model why the picture is missing:\n%s", bodies[0])
	}
}

// 分类器必须窄：非视觉的失败（鉴权/限流/5xx/超大图）不得把模型降级成 unsupported。
// 一个假阳性会永久关掉一个本来能看图的 profile。
func TestF370VisionClassifierIgnoresUnrelatedFailures(t *testing.T) {
	ResetVisionState("")
	cases := []struct {
		err  string
		want bool
	}{
		{"openai: status 400: Invalid content type. image_url is only supported by certain models.", true},
		{"anthropic: status 400: image content is not supported for this model", true},
		{"openai: status 422: input_image unsupported", true},
		// 不是视觉问题：
		{"openai: status 401: invalid api key", false},
		{"openai: status 403: subscription required", false},
		{"openai: status 429: rate_limit_exceeded", false},
		{"openai: status 500: internal error", false},
		{"openai: status 400: request too large for image content", false}, // 可修复，非能力事实
		{"openai: status 400: unsupported_parameter: max_tokens", false},   // 与图片无关
		{"", false},
	}
	for _, c := range cases {
		var err error
		if c.err != "" {
			err = errors.New(c.err)
		}
		if got := IsVisionRefusal(err); got != c.want {
			t.Errorf("IsVisionRefusal(%q) = %v, want %v", c.err, got, c.want)
		}
	}
}

// 恢复记忆：重启后回到 unknown（重新学习）。这条钉住「不做持久化」的设计——
// 持久化会让一次误判永久污染一个 profile。
func TestF370VisionStateIsNotPersistedAcrossReset(t *testing.T) {
	cfg := f370Cfg("f370-reset")
	MarkVisionUnsupported(VisionKey(cfg))
	if s := VisionStateOf(VisionKey(cfg)); s != VisionUnsupported {
		t.Fatalf("state = %q, want unsupported", s)
	}
	ResetVisionState("") // 等价于进程重启
	if s := VisionStateOf(VisionKey(cfg)); s != VisionUnknown {
		t.Fatalf("after reset state = %q, want unknown (safe state: try once)", s)
	}
}

// 上下文作用域：图只能挂在【点它名字的那一轮】。压缩器/侧问会拿到同一个 run ctx，
// 把 20 张图塞进摘要请求是纯成本、没有读者。
func TestF370ImagesDoNotLeakIntoOtherRequests(t *testing.T) {
	ResetVisionState("")
	cfg := f370Cfg("f370-scope")
	ctx := WithTurnImages(context.Background(), []TurnImage{f370Image("/w/uploads/only.png")})
	p := &openaiProvider{cfg: cfg}

	// 一条【不】提这张图的请求（模拟压缩摘要）：不得带像素。
	raw, out, err := p.buildBodyCtx(ctx, CompletionRequest{Messages: []Message{UserText("请总结以上对话")}}, false)
	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	if strings.Contains(string(raw), "data:image/") || out.Attached != 0 {
		t.Fatalf("像素泄漏到了不含该图路径的请求里（attached=%d）:\n%s", out.Attached, raw)
	}
	// 而且不得注入「图片未送达」的提示——摘要器不需要知道这件事。
	if strings.Contains(string(raw), "不支持图片输入") || strings.Contains(string(raw), "图片未能随本条消息送达") {
		t.Fatalf("给一个没有图片的请求注入了图片提示:\n%s", raw)
	}
}

// 已经可见的图不得重复发送（模型 Read 过它，或上一轮已经带过）。
func TestF370AlreadyVisibleImageIsNotDuplicated(t *testing.T) {
	ResetVisionState("")
	cfg := f370Cfg("f370-dup")
	path := "/w/uploads/dup.png"
	msgs := []Message{
		{Role: RoleUser, Content: []ContentBlock{
			TextBlock("看图\n\n【用户上传的附件】(绝对路径)：\n- " + path),
			ImageBlock(ImagePNG, f370PNG), // Read 已经把它带进来了
		}},
	}
	ctx := WithTurnImages(context.Background(), []TurnImage{f370Image(path)})
	p := &openaiProvider{cfg: cfg}
	raw, out, err := p.buildBodyCtx(ctx, CompletionRequest{Messages: msgs}, false)
	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	if out.Attached != 0 {
		t.Fatalf("attached=%d, want 0 (already on the wire)", out.Attached)
	}
	if n := strings.Count(string(raw), "data:image/png;base64,"+f370PNG); n != 1 {
		t.Fatalf("图片被发送了 %d 次，应为 1 次:\n%s", n, raw)
	}
}

// 无附件的纯文本轮：请求体必须逐字节不变（所有既有的文本用例都依赖这一条）。
func TestF370TextOnlyTurnIsUnchanged(t *testing.T) {
	ResetVisionState("")
	cfg := f370Cfg("f370-text")
	msgs := []Message{UserText("只聊天，没有图")}
	ctx := WithTurnImages(context.Background(), []TurnImage{f370Image("/w/uploads/none.png")})

	p := &openaiProvider{cfg: cfg}
	withCtx, out, err := p.buildBodyCtx(ctx, CompletionRequest{Messages: msgs}, false)
	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	plain, _, err := p.buildBodyCtx(context.Background(), CompletionRequest{Messages: msgs}, false)
	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	if string(withCtx) != string(plain) {
		t.Fatalf("一个不含图片路径的纯文本请求被改写了:\n%s\n--- vs ---\n%s", withCtx, plain)
	}
	if out.Attached != 0 {
		t.Fatalf("attached=%d, want 0", out.Attached)
	}
}

// HasImageContent / CountImageContent 必须与适配器「真正会序列化」的口径一致：
// 坏的 media type 或空 data 不算（适配器会丢掉它们）。
func TestF370ImageCountMatchesWireRule(t *testing.T) {
	msgs := []Message{{Role: RoleUser, Content: []ContentBlock{
		TextBlock("x"),
		ImageBlock(ImagePNG, f370PNG),           // counts
		ImageBlock("image/bmp", f370PNG),        // adapter drops it
		{Type: BlockImage, MediaType: ImagePNG}, // empty data: adapter drops it
		{Type: BlockToolResult, Content: []ContentBlock{ImageBlock(ImagePNG, f370PNG)}}, // nested counts
	}}}
	if n := CountImageContent(msgs); n != 2 {
		t.Fatalf("CountImageContent = %d, want 2", n)
	}
	if !HasImageContent(msgs) {
		t.Fatal("HasImageContent must see the nested tool_result image")
	}
	if HasImageContent([]Message{UserText("none")}) {
		t.Fatal("HasImageContent true for a text-only message")
	}
}
