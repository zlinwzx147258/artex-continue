package llm

import (
	"context"
	"log"
	"os"
	"strings"
	"sync"
	"testing"
)

// =============================================================================
// F378 · R377 缺口的红/绿：「直传成功」在生产侧没有独立信号。
//
// R377 原话：「attach 结果只写进给模型的 note，不落 activity/日志 ⇒ 生产侧没有
// 独立的"直传成功"信号，只能间接推断。建议补一行日志。」它的验证困难就是证据：
// startup-b31.log（856 行 / 335 次 llm）里 `image|vision|turnImages|upload` = 0。
//
// 四个场景各自在修复前失败：
//  ① 支持 vision + 带 2 张图：修前日志 0 行、health 无 vision 键 → 现在 1 行 + 计数；
//  ② 不支持 vision + 带 2 张图：修前静默扣留 → 现在明确说「扣留 2 张」；
//  ③ 不带图：必须依旧完全静默（不许刷屏）；
//  ④ health 的计数必须真实反映登记表与流量。
//
// 另外两条是本文件自己加的钉子：日志不泄露密钥，且带图的长期轮询不会刷屏。
// =============================================================================

// f378Capture 把标准 logger 的输出收进 buffer。log 是进程全局的，所以必须加锁
// 并且串行化：并发测试同时改写 log.SetOutput，彼此的日志会串台。
var f378LogMu sync.Mutex

func f378CaptureLog(t *testing.T) func() []string {
	t.Helper()
	f378LogMu.Lock()
	var mu sync.Mutex
	var lines []string
	prev := log.Writer()
	prevFlags := log.Flags()
	log.SetFlags(0)
	log.SetOutput(f378Writer{mu: &mu, add: func(s string) { lines = append(lines, s) }})
	return func() []string {
		log.SetOutput(prev)
		log.SetFlags(prevFlags)
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, len(lines))
		copy(out, lines)
		f378LogMu.Unlock()
		return out
	}
}

type f378Writer struct {
	mu  *sync.Mutex
	add func(string)
}

func (w f378Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	// log.Logger 每次 Write 是一条完整记录（含结尾换行）。
	w.add(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// f378VisionLines 只留本特性的行，避免其它包内日志干扰断言。
func f378VisionLines(lines []string) []string {
	var out []string
	for _, l := range lines {
		if strings.Contains(l, "[vision]") {
			out = append(out, l)
		}
	}
	return out
}

// f378Setup 重置登记表与计数器，并造一条「用户上传了 2 张图」的轮。
func f378Setup(t *testing.T, model string) (Config, context.Context, string, string) {
	t.Helper()
	ResetVisionState("")
	ResetVisionStats()
	t.Cleanup(func() { ResetVisionState(""); ResetVisionStats() })

	cfg := Config{Format: FormatOpenAI, BaseURL: "http://f378.test", Model: model}
	p1 := "/w/uploads/f378-a.png"
	p2 := "/w/uploads/f378-b.png"
	turn := UserText("看这两张图\n\n【用户上传的附件】(绝对路径)：\n- " + p1 + "（1.2 KB）\n- " + p2 + "（1.2 KB）")
	ctx := WithTurnImages(context.Background(), []TurnImage{
		{Path: p1, MediaType: ImagePNG, Data: f370PNG, Size: 88},
		{Path: p2, MediaType: ImagePNG, Data: f370PNG, Size: 88},
	})
	ctx = WithVisionScope(ctx, "conv-7", "3")
	_ = turn
	return cfg, ctx, p1, p2
}

func f378Msgs(p1, p2 string) []Message {
	return []Message{UserText("看这两张图\n\n【用户上传的附件】(绝对路径)：\n- " + p1 + "（1.2 KB）\n- " + p2 + "（1.2 KB）")}
}

// -----------------------------------------------------------------------------
// 场景 ①：支持 vision + 带 2 张图 ⇒ 必须有一行「直传 2 张图」。
//
// 红（修前）：applyTurnImages 全程 0 个 log.Printf，health 里没有 vision 键 ——
// 生产无法证明 F370 工作过（这正是 R377 的实测结论）。
// 绿（修后）：1 行含 scope=conv-7 / profile=3 / 直传 2 张 / 状态=supported。
// -----------------------------------------------------------------------------
func TestF378AttachIsLoggedWhenPixelsTravel(t *testing.T) {
	cfg, ctx, p1, p2 := f378Setup(t, "f378-supported")
	MarkVisionSupported(VisionKey(cfg))
	flush := f378CaptureLog(t)

	p := &openaiProvider{cfg: cfg}
	raw, out, err := p.buildBodyCtx(ctx, CompletionRequest{Messages: f378Msgs(p1, p2)}, false)
	lines := f378VisionLines(flush())

	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	if out.Attached != 2 || !strings.Contains(string(raw), "data:image/png;base64,") {
		t.Fatalf("前提不成立：像素没送达（attached=%d）", out.Attached)
	}
	if len(lines) != 1 {
		t.Fatalf("期望恰好 1 行 vision 日志，得到 %d 行: %v", len(lines), lines)
	}
	line := lines[0]
	for _, want := range []string{"scope=conv-7", "profile=3", "直传 2 张图", "状态=supported"} {
		if !strings.Contains(line, want) {
			t.Fatalf("日志缺少 %q:\n%s", want, line)
		}
	}
}

// -----------------------------------------------------------------------------
// 场景 ②：不支持 vision + 带 2 张图 ⇒ 必须明确说「扣留 2 张」及原因。
//
// 红（修前）：像素被静默扣留，日志 0 行 —— 运维看不出「图为什么没到」。
// 绿（修后）：1 行含 扣留 2 张 / 状态=unsupported / 模型看不到像素。
// -----------------------------------------------------------------------------
func TestF378WithheldIsLoggedEveryTime(t *testing.T) {
	cfg, ctx, p1, p2 := f378Setup(t, "f378-blind")
	MarkVisionUnsupported(VisionKey(cfg))
	flush := f378CaptureLog(t)

	p := &openaiProvider{cfg: cfg}
	raw, out, err := p.buildBodyCtx(ctx, CompletionRequest{Messages: f378Msgs(p1, p2)}, false)
	lines := f378VisionLines(flush())

	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	if strings.Contains(string(raw), "data:image/") || out.Attached != 0 {
		t.Fatalf("前提不成立：像素不该送出（attached=%d）", out.Attached)
	}
	if len(lines) != 1 {
		t.Fatalf("期望 1 行扣留日志，得到 %d 行: %v", len(lines), lines)
	}
	line := lines[0]
	for _, want := range []string{"扣留 2 张图", "状态=unsupported", "模型看不到像素", "scope=conv-7"} {
		if !strings.Contains(line, want) {
			t.Fatalf("日志缺少 %q:\n%s", want, line)
		}
	}

	// 关键：扣留【每次都打】。只打一次的话，用户第三次发图仍然不知道为什么没到。
	flush2 := f378CaptureLog(t)
	_, _, err = p.buildBodyCtx(ctx, CompletionRequest{Messages: f378Msgs(p1, p2)}, false)
	again := f378VisionLines(flush2())
	if err != nil {
		t.Fatalf("buildBody(2): %v", err)
	}
	if len(again) != 1 {
		t.Fatalf("第二次扣留也必须留痕，得到 %d 行: %v", len(again), again)
	}
}

// -----------------------------------------------------------------------------
// 场景 ③：不带图 ⇒ 完全静默。
//
// 这条防的正是「为了可观测性而刷屏」：纯文本会话每轮都打一行 vision 日志，
// 会把 856 行里塞满噪音，反而让人更找不到真正的直传证据。
// -----------------------------------------------------------------------------
func TestF378TextOnlyTurnIsSilent(t *testing.T) {
	cfg, _, _, _ := f378Setup(t, "f378-quiet")
	flush := f378CaptureLog(t)

	p := &openaiProvider{cfg: cfg}
	if _, _, err := p.buildBodyCtx(context.Background(), CompletionRequest{Messages: []Message{UserText("只聊天，没有图")}}, false); err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	// 带着图片的 ctx 但这一轮请求没提任何图片路径（压缩器/侧问）：也不许出声。
	ctxWithImagesOnly := WithTurnImages(context.Background(), []TurnImage{
		{Path: "/w/uploads/x.png", MediaType: ImagePNG, Data: f370PNG, Size: 88},
	})
	if _, _, err := p.buildBodyCtx(ctxWithImagesOnly, CompletionRequest{Messages: []Message{UserText("请总结以上对话")}}, false); err != nil {
		t.Fatalf("buildBody(2): %v", err)
	}
	if lines := f378VisionLines(flush()); len(lines) != 0 {
		t.Fatalf("不带图的请求必须静默，得到: %v", lines)
	}
	if got := VisionHealthFields()["turns_with_images"]; got != int64(0) {
		t.Fatalf("不带图的请求不该计入 turns_with_images，得到 %v", got)
	}
}

// -----------------------------------------------------------------------------
// 场景 ④：health 的能力表必须真实反映登记表。
//
// 红（修前）：VisionHealthFields 不存在，/api/health 没有 vision 键。
// 绿（修后）：known/supported/unsupported 计数与逐模型行都成立，端点已脱敏。
// -----------------------------------------------------------------------------
func TestF378HealthFieldsReflectRegistry(t *testing.T) {
	ResetVisionState("")
	ResetVisionStats()
	t.Cleanup(func() { ResetVisionState(""); ResetVisionStats() })

	okCfg := Config{Format: FormatOpenAI, BaseURL: "https://gw.example.com/v1/secret-path?key=SK-LEAK", Model: "f378-health-ok"}
	blindCfg := Config{Format: FormatAnthropic, BaseURL: "https://other.example.com", Model: "f378-health-blind"}

	// 先走一次真实流量，让计数器与状态都有内容。
	ctx := WithTurnImages(context.Background(), []TurnImage{
		{Path: "/w/u/one.png", MediaType: ImagePNG, Data: f370PNG, Size: 88},
		{Path: "/w/u/two.png", MediaType: ImagePNG, Data: f370PNG, Size: 88},
	})
	turn := []Message{UserText("看图 /w/u/one.png /w/u/two.png")}
	p := &openaiProvider{cfg: okCfg}
	if _, _, err := p.buildBodyCtx(ctx, CompletionRequest{Messages: turn}, false); err != nil { // unknown → 直传
		t.Fatalf("buildBody: %v", err)
	}
	MarkVisionSupported(VisionKey(okCfg))
	MarkVisionUnsupported(VisionKey(blindCfg))

	f := VisionHealthFields()
	if f["known"] != 2 || f["supported"] != 1 || f["unsupported"] != 1 || f["unknown"] != 0 {
		t.Fatalf("能力表计数错误: known=%v supported=%v unsupported=%v unknown=%v",
			f["known"], f["supported"], f["unsupported"], f["unknown"])
	}
	if f["turns_with_images"] != int64(1) {
		t.Fatalf("turns_with_images = %v, want 1", f["turns_with_images"])
	}
	if f["attached"] != int64(2) {
		t.Fatalf("attached = %v, want 2", f["attached"])
	}

	models, _ := f["models"].([]map[string]any)
	if len(models) != 2 {
		t.Fatalf("models 应有 2 行，得到 %d", len(models))
	}
	var sawOK bool
	for _, m := range models {
		if m["model"] == "f378-health-ok" {
			sawOK = true
			if m["state"] != "supported" || m["attached"] != int64(2) {
				t.Fatalf("支持的模型行不对: %v", m)
			}
		}
		// 脱敏：既不许出现 query 里的密钥，也不许出现路径。
		ep, _ := m["endpoint"].(string)
		for _, leak := range []string{"SK-LEAK", "secret-path", "?key="} {
			if strings.Contains(ep, leak) {
				t.Fatalf("endpoint 泄露了 %q: %s", leak, ep)
			}
		}
	}
	if !sawOK {
		t.Fatalf("能力表里找不到那个支持的模型: %v", models)
	}
}

// 防刷屏：同一模型连续带图 25 次，日志行数必须有界（首次 1 行 + 每 10 次 1 行），
// 而不是 25 行。R377 要的是「证明它工作过」，不是把日志淹掉。
func TestF378RepeatedTurnsDoNotFloodTheLog(t *testing.T) {
	cfg, ctx, p1, p2 := f378Setup(t, "f378-flood")
	c := Config{Format: FormatOpenAI, BaseURL: cfg.BaseURL, Model: cfg.Model}
	MarkVisionSupported(VisionKey(c))
	flush := f378CaptureLog(t)

	p := &openaiProvider{cfg: c}
	for i := 0; i < 25; i++ {
		if _, _, err := p.buildBodyCtx(ctx, CompletionRequest{Messages: f378Msgs(p1, p2)}, false); err != nil {
			t.Fatalf("buildBody(%d): %v", i, err)
		}
	}
	lines := f378VisionLines(flush())
	// 第 1 次（首次证据）+ 第 10、20 次（每 10 次汇总）= 3 行。
	if len(lines) > 3 {
		t.Fatalf("25 次带图打了 %d 行日志，正在刷屏:\n%s", len(lines), strings.Join(lines, "\n"))
	}
	if len(lines) == 0 {
		t.Fatal("一次都没打 —— 反而回到了 R377 的缺口")
	}
	// 但计数器必须一次不落，health 才是真话。
	f := VisionHealthFields()
	if f["attached"] != int64(50) {
		t.Fatalf("attached = %v, want 50 (25 轮 × 2 张)", f["attached"])
	}
}

// 状态迁移必须留痕：这是「图突然不来了」唯一的现场证据。
func TestF378StateTransitionIsLogged(t *testing.T) {
	ResetVisionState("")
	ResetVisionStats()
	t.Cleanup(func() { ResetVisionState(""); ResetVisionStats() })

	cfg := Config{Format: FormatOpenAI, BaseURL: "http://f378-trans.test", Model: "f378-trans"}
	flush := f378CaptureLog(t)

	MarkVisionSupported(VisionKey(cfg))   // unknown → supported：必须留痕
	MarkVisionSupported(VisionKey(cfg))   // 同值重复：静默
	MarkVisionUnsupported(VisionKey(cfg)) // supported → unsupported：必须留痕
	lines := f378VisionLines(flush())

	if len(lines) != 2 {
		t.Fatalf("期望 2 行迁移日志（同值重复不算），得到 %d 行: %v", len(lines), lines)
	}
	if !strings.Contains(lines[0], "unknown") || !strings.Contains(lines[0], "supported") {
		t.Fatalf("第一行应记录 unknown → supported: %s", lines[0])
	}
	if !strings.Contains(lines[1], "supported") || !strings.Contains(lines[1], "unsupported") {
		t.Fatalf("第二行应记录 supported → unsupported: %s", lines[1])
	}
}

// 日志绝不能带密钥：BaseURL 可能是带 userinfo 的代理式地址，APIKey 永远不许出现。
func TestF378LogsNeverLeakCredentials(t *testing.T) {
	ResetVisionState("")
	ResetVisionStats()
	t.Cleanup(func() { ResetVisionState(""); ResetVisionStats() })

	cfg := Config{Format: FormatOpenAI,
		BaseURL: "https://user:SUPERSECRET@proxy.example.com/v1/gw?key=APPSECRET",
		APIKey:  "SK-MUST-NOT-LEAK",
		Model:   "f378-leak"}
	flush := f378CaptureLog(t)
	MarkVisionSupported(VisionKey(cfg))
	ctx := WithTurnImages(context.Background(), []TurnImage{
		{Path: "/w/u/l.png", MediaType: ImagePNG, Data: f370PNG, Size: 88},
	})
	p := &openaiProvider{cfg: cfg}
	if _, _, err := p.buildBodyCtx(ctx, CompletionRequest{Messages: []Message{UserText("看图 /w/u/l.png")}}, false); err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	logs := strings.Join(flush(), "\n")
	for _, leak := range []string{"SUPERSECRET", "APPSECRET", "SK-MUST-NOT-LEAK", "/v1/gw"} {
		if strings.Contains(logs, leak) {
			t.Fatalf("日志泄露了 %q:\n%s", leak, logs)
		}
	}
	// 也绝不能出现在 health 里。
	fieldJSON := f378Flatten(VisionHealthFields())
	for _, leak := range []string{"SUPERSECRET", "APPSECRET", "SK-MUST-NOT-LEAK"} {
		if strings.Contains(fieldJSON, leak) {
			t.Fatalf("health 泄露了 %q: %s", leak, fieldJSON)
		}
	}
	if !strings.Contains(fieldJSON, "https://proxy.example.com") {
		t.Fatalf("health 应保留脱敏后的 host 以便定位: %s", fieldJSON)
	}
}

// f378Flatten 把 health 字段拍平成字符串，便于做「不许出现」断言。
func f378Flatten(f map[string]any) string {
	var b strings.Builder
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case string:
			b.WriteString(t)
			b.WriteString(" ")
		case map[string]any:
			for _, x := range t {
				walk(x)
			}
		case []map[string]any:
			for _, x := range t {
				walk(x)
			}
		}
	}
	walk(f)
	return b.String()
}

func TestMain(m *testing.M) {
	// 保证测试退出后不会把捕获 writer 留给别的包。
	code := m.Run()
	log.SetOutput(os.Stderr)
	os.Exit(code)
}
