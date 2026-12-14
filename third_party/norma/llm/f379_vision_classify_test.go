package llm

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// =============================================================================
// F379 · R376 R1 的双向修复（P2）。
//
// R376 只报告了一半。真正的缺陷是**双向**的，而且两个方向都由同一条设计错误
// 造成：`visionSubjectRe` 既当「提到了图像」的证据，又当「必须提到的前置条件」。
//
//	假阳性(FP)：subject 收进了 `content type`/`image type` —— 格式词，不是图像词。
//	   而 reject 收进了 `invalid content type`/`unsupported`（同一短语的子串）
//	   ⇒ 一句话同时满足两半 ⇒ 被判成「视觉被拒绝」。
//	   实测 `status 400: invalid content type for tool_result block` 命中。
//	   后果：与视觉无关的格式错误让一个能看图的模型永久降级。
//
//	假阴性(FN，更严重)：subject 作为**前置必要条件**，把最典型的拒绝措辞滤掉了。
//	   `image not supported` 不含 image_url / input_image / image content /
//	   image type / content type 中的任何一项 ⇒ subject=false ⇒ 永远不判 reject。
//	   实测 `image not supported`、`this model does not support images`、
//	   `vision is not supported` 全部漏判。
//	   后果：真视觉拒绝被当成未知错误 ⇒ unsupported 永远学不到 ⇒ **每次发图都白
//	   烧一次 400**，且用户得不到「换模型」的提示。这比误判更糟。
//
// 修法（不是调词表，是改结构）：
//  ① 把**格式词**（content type / image type）从两套判据里彻底删除 —— 于是
//     「一句话同时满足两半」在**结构上不可能**，而不是靠黑名单事后排除；
//  ② subject 换成**真正的模态名词**（image_url / input_image / image content /
//     image block / image input / image token / image / vision / visual /
//     multimodal / 图像 / 图片 / 视觉 / 多模态），能认出 `does not support
//     images` 这种措辞 ⇒ 假阴性消失；
//  ③ reject 仍必须与「提到图像」**同时**出现（否则 `unsupported content type`
//     这种与图无关的话仍会被判），但两套判据的**词汇表不再重叠** ⇒ 互斥；
//  ④ 两个**额外排除**，方向都是「宁可漏判也不误判」：
//     - 输出/生成类（`image generation is not supported`）：「文生图不支持」与
//       「看图不支持」是两种能力，判错会永久降级一个能看图的模型；
//     - 弱主语 + 工具上下文（`tool_result: field "image" is not supported`）：
//       裸 `image` 可能是工具参数名；`image content`/`vision` 这类强主语即使在
//       tool_result 里也仍是视觉拒绝（该条真拒绝不得被这条排除误杀）。
// =============================================================================

// f379Cases 是判据矩阵。want=true 的每一条都必须仍被识别（不能修过头），
// want=false 的每一条都必须不被识别（误判方向）。
//
// 这张表是这一轮最有价值的资产：任何人再动判据，拿它跑一遍就知道有没有修坏。
func f379Cases() []struct {
	err  string
	want bool
	why  string
} {
	return []struct {
		err  string
		want bool
		why  string
	}{
		// ---- 必须判为「视觉拒绝」(want=true) ----
		// 漏判方向（R376 未报告，lead 实测发现）：最典型的三种措辞
		{"status 400: image not supported", true, "FN：旧判据漏判（不含 image_url/content type）"},
		{"status 400: this model does not support images", true, "FN：旧判据漏判"},
		{"status 400: vision is not supported", true, "FN：旧判据漏判"},
		// 既有测试套必须保持绿（f370_vision_test.go 的三条真拒绝）
		{"openai: status 400: Invalid content type. image_url is only supported by certain models.", true, "既有绿"},
		{"anthropic: status 400: image content is not supported for this model", true, "既有绿"},
		{"openai: status 422: input_image unsupported", true, "既有绿"},
		// 真拒绝的其他常见措辞
		{"status 400: image_url only supported by certain models", true, "真拒绝"},
		{"status 400: invalid content type: image/png not supported", true, "真拒绝（弱主语+强上下文）"},
		{"status 400: image type not supported by this model", true, "真拒绝（R376 把这条也说成误判，其实判对）"},
		{"status 400: multimodal input is unsupported", true, "真拒绝"},
		{"status 400: 该模型不支持图片输入", true, "真拒绝（中文）"},
		// 强主语出现在 tool_result 里仍是视觉拒绝：排除项不得误杀
		{"status 400: tool_result: image content is not supported", true, "真拒绝（tool_result 内的强主语）"},

		// ---- 必须【不】判为「视觉拒绝」(want=false) ----
		// 误判方向（R376 R1 实测的 4 例里真正误判的 2 例）
		{"status 400: invalid content type for tool_result block", false, "FP：R376 的误判 #1"},
		{"status 400: unsupported content type", false, "FP：R376 的误判 #2"},
		{"status 400: unsupported content type: text/event-stream", false, "FP：与图无关的媒体类型"},
		// 输出/生成 ≠ 输入
		{"status 400: image generation is not supported", false, "FP：文生图不支持，不是看图不支持"},
		// 弱主语 + 工具上下文
		{`status 400: tool_result: field "image" is not supported`, false, "FP：裸 image 是参数名"},
		// 无关失败（鉴权/限流/5xx/超长/参数），既有测试套已钉住
		{"openai: status 401: invalid api key", false, "无关"},
		{"openai: status 403: subscription required", false, "无关"},
		{"openai: status 429: rate_limit_exceeded", false, "无关"},
		{"openai: status 500: internal error", false, "无关"},
		{"openai: status 400: unsupported_parameter: max_tokens", false, "无关"},
		{"status 400: context length exceeded", false, "无关"},
		{"status 400: request too large for image content", false, "可修复，非能力事实"},
		{"", false, "空错误"},
	}
}

// TestF379ClassifierIsExclusiveBothWays — 判据矩阵：两个方向同时成立。
// 红（修复前）：want=true 的 3 条 FN + want=false 的 3 条 FP 全部失败。
func TestF379ClassifierIsExclusiveBothWays(t *testing.T) {
	var fp, fn []string
	for _, c := range f379Cases() {
		var err error
		if c.err != "" {
			err = errors.New(c.err)
		}
		got := IsVisionRefusal(err)
		if got == c.want {
			continue
		}
		if got {
			fp = append(fp, fmt.Sprintf("FP  %q（%s）", c.err, c.why))
		} else {
			fn = append(fn, fmt.Sprintf("FN  %q（%s）", c.err, c.why))
		}
	}
	if len(fp) > 0 {
		t.Errorf("R1 误判 %d 例（与视觉无关却判为视觉拒绝，会永久降级一个能看图的模型）:\n  %s",
			len(fp), strings.Join(fp, "\n  "))
	}
	if len(fn) > 0 {
		t.Errorf("R1 漏判 %d 例（真视觉拒绝未识别 ⇒ 每次发图都白烧一次 400，且用户拿不到换模型提示）:\n  %s",
			len(fn), strings.Join(fn, "\n  "))
	}
}

// TestF379CriteriaVocabularyIsDisjoint — 结构性保证：两套判据的词汇表不得重叠。
//
// 这条测试钉住「互斥」的**根因**：只要有人往两套判据里塞了同一个词（比如再次
// 加回 content type），「一句话同时满足两半」的歧义就回来了。词表不重叠 ⇒ 同一
// 短语无法既是「提到图像」的证据又是「否认它」的证据。
func TestF379CriteriaVocabularyIsDisjoint(t *testing.T) {
	probes := []string{
		"image", "images", "image_url", "input_image", "image content",
		"image type", "content type", "multimodal", "vision", "visual",
		"not supported", "unsupported", "invalid content type", "图像", "图片", "视觉",
	}
	for _, p := range probes {
		sub := visionSubjectRe.MatchString(p)
		rej := visionRejectRe.MatchString(p)
		if sub && rej {
			t.Errorf("判据重叠：%q 同时被 visionSubjectRe 与 visionRejectRe 接受 —— "+
				"这正是 R376 R1 的根因（一句话同时满足两半）", p)
		}
	}
}

// TestF379FormatWordsCannotFormAVerdict — R376 R1 的直接根因钉住。
//
// `content type` 是**格式词**，与图像无关。旧判据把它同时放进 subject 和 reject，
// 于是「只提到 content type」的一句话就足以构成「视觉拒绝」。修复后，格式词本身
// 既不能提供 subject，也不能单独构成判定。
//
// 注意 `image type`：它必定命中 subject —— 因为里面就有模态词 `image`，而裸
// `image` 是识别 `image not supported` 这类真拒绝所必需的（见下一条用例）。
// 这不是缺陷：`image type ... not supported` 的确是真视觉拒绝。真正要钉住的是
// 「格式词不能**单独**成判」以及「两套词表不重叠」（后者见 disjoint 用例）。
func TestF379FormatWordsCannotFormAVerdict(t *testing.T) {
	// ① 纯格式词不得提供 subject。
	for _, w := range []string{"content type", "invalid content type"} {
		if visionSubjectRe.MatchString(w) {
			t.Errorf("visionSubjectRe 把纯格式词 %q 当作「提到了图像」", w)
		}
	}
	// ② 只提到格式词的 400 不得被判为视觉拒绝（旧判据红在这两条上）。
	for _, s := range []string{
		"status 400: invalid content type",
		"status 400: content type is not supported",
	} {
		if IsVisionRefusal(errors.New(s)) {
			t.Errorf("纯格式错误被判成视觉拒绝（会永久降级一个能看图的模型）: %q", s)
		}
	}
	// ③ 但带真实模态主语的格式拒绝仍须识别 —— 不能修过头。
	if !IsVisionRefusal(errors.New("status 400: image type not supported by this model")) {
		t.Error("`image type ... not supported` 是真视觉拒绝，被修过头漏掉了")
	}
}

// TestF379GenericDenialIsNotVision — 反向的边界：泛泛的「不支持」不得单独构成
// 视觉拒绝。两套判据必须**同时**成立，缺 subject 的一律 false。
func TestF379GenericDenialIsNotVision(t *testing.T) {
	for _, s := range []string{
		"status 400: this endpoint is not supported",
		"status 400: unsupported media type",
		"status 400: parameter xyz is unsupported",
	} {
		if IsVisionRefusal(errors.New(s)) {
			t.Errorf("与图像无关的通用拒绝被判成视觉拒绝: %q", s)
		}
	}
}

// -----------------------------------------------------------------------------
// 缺陷 2：误判后的恢复途径（R376：「ResetVisionState 在生产代码 0 个调用点，
// 只能重启进程」）。
//
// 修法选**时间衰减**（不在 server/ 新增管理端点）：
//  - 端点要改 server/server.go 的路由表，而 F378 正在改同一文件的 health handler，
//    同文件加 route 必然撞车（lead 已同意这个取舍）；
//  - 删除或改写：运维不需要在误判发生后"知道该打哪个接口"，也不需要重启进程。
//
// 为什么是 unsupported 衰减而 supported 不衰减：supported 是「实测接受过像素」的
// 肯定事实，衰减它只会让一个确定能看图的模型无故再冒一次 400。
// -----------------------------------------------------------------------------

// f379DecayTTL 被钉住：改生产值会立刻让这里的断言失败（否则「TTL 被改成 1 秒」
// 这种事会静默通过）。
const f379DecayTTL = 24 * time.Hour

// TestF379UnsupportedDecaysBackToUnknown — 核心红/绿。
// 红（修复前）：VisionStateOf 永远 supported→unsupported，只能靠 ResetVisionState
// （0 生产调用点）或重启进程恢复。
// 绿（修复后）：超过 TTL 自动回到 unknown，下一次发图会重试一次。
func TestF379UnsupportedDecaysBackToUnknown(t *testing.T) {
	ResetVisionState("")
	defer ResetVisionState("")
	if got := VisionDecayTTL(); got != f379DecayTTL {
		t.Fatalf("VisionDecayTTL() = %v，want %v", got, f379DecayTTL)
	}

	key := VisionKey(f379Cfg("f379-decay"))
	MarkVisionUnsupported(key)
	if s := VisionStateOf(key); s != VisionUnsupported {
		t.Fatalf("刚标记后 = %q，want unsupported", s)
	}

	// TTL 内必须仍然降级 —— 否则「每天最多一次重试」变成「每次都重试」。
	ageVisionVerdict(key, time.Now().Add(-(f379DecayTTL - time.Minute)))
	if s := VisionStateOf(key); s != VisionUnsupported {
		t.Fatalf("TTL 内（已过 %v）= %q，want unsupported —— 衰减过早会让每次发图都重试",
			f379DecayTTL-time.Minute, s)
	}

	// TTL 后回到 unknown —— 这就是恢复途径本身。
	ageVisionVerdict(key, time.Now().Add(-(f379DecayTTL + time.Minute)))
	if s := VisionStateOf(key); s != VisionUnknown {
		t.Fatalf("TTL 后 = %q，want unknown（误判必须能自愈，否则只能重启进程）", s)
	}
}

// TestF379SupportedDoesNotDecay — 不能衰减过头。
func TestF379SupportedDoesNotDecay(t *testing.T) {
	ResetVisionState("")
	defer ResetVisionState("")
	key := VisionKey(f379Cfg("f379-supported-sticky"))
	MarkVisionSupported(key)
	ageVisionVerdict(key, time.Now().Add(-100*f379DecayTTL))
	if s := VisionStateOf(key); s != VisionSupported {
		t.Fatalf("supported 过期后 = %q，want supported（肯定事实不衰减）", s)
	}
}

// TestF379DecayedVerdictLetsPixelsThrough — 端到端：衰减必须真的让像素重新上路。
//
// 只让 VisionStateOf 返回 unknown 而闸门仍按旧判断走，就是「修了登记表没修行为」
// —— 用户依然看不到图。这条把恢复途径钉在**闸门**上。
func TestF379DecayedVerdictLetsPixelsThrough(t *testing.T) {
	ResetVisionState("")
	defer ResetVisionState("")
	cfg := f379Cfg("f379-decay-gate")
	key := VisionKey(cfg)
	path := "/w/uploads/decay.png"
	MarkVisionUnsupported(key)
	ageVisionVerdict(key, time.Now().Add(-(f379DecayTTL + time.Minute)))

	ctx := WithTurnImages(t.Context(), []TurnImage{f379Image(path)})
	p := &openaiProvider{cfg: cfg}
	raw, out, err := p.buildBodyCtx(ctx, CompletionRequest{Messages: f379Turn(path)}, false)
	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	// 红（修复前）：过期后仍然扣留像素，用户永久看不到图。
	if !strings.Contains(string(raw), f379PNG) || out.Attached != 1 {
		t.Fatalf("降级过期后像素仍被扣留（attached=%d）—— 恢复途径没有接在闸门上:\n%s", out.Attached, raw)
	}
}

// TestF379ProbeIsSingleFlight — lead 指出的并发问题：TTL 到期的瞬间若有一批
// 并发请求，不能每个都带一次图（真实 provider 就是每个都一个 400）。
//
// 期望：第 1 个请求获准带图（开窗），其余在窗口内一律扣留。
func TestF379ProbeIsSingleFlight(t *testing.T) {
	ResetVisionState("")
	defer ResetVisionState("")
	cfg := f379Cfg("f379-probe-once")
	key := VisionKey(cfg)
	path := "/w/uploads/probe.png"
	MarkVisionUnsupported(key)
	ageVisionVerdict(key, time.Now().Add(-(f379DecayTTL + time.Minute)))

	ctx := WithTurnImages(t.Context(), []TurnImage{f379Image(path)})
	p := &openaiProvider{cfg: cfg}
	req := CompletionRequest{Messages: f379Turn(path)}

	attached, withheld := 0, 0
	for i := 0; i < 20; i++ {
		raw, out, err := p.buildBodyCtx(ctx, req, false)
		if err != nil {
			t.Fatalf("第 %d 次 buildBody: %v", i, err)
		}
		if out.Attached > 0 {
			attached++
			if !strings.Contains(string(raw), f379PNG) {
				t.Fatalf("第 %d 次报了 attached 但请求体没有像素:\n%s", i, raw)
			}
		} else {
			withheld++
		}
	}
	if attached != 1 {
		t.Errorf("20 个并发请求中有 %d 个带了图，want 恰好 1（否则到期的模型被并发打 %d 次 400）",
			attached, attached)
	}
	if withheld != 19 {
		t.Errorf("扣留 %d 个，want 19", withheld)
	}
}

// TestF379ProbeWindowMessageDoesNotClaimBlind — 探针窗口内的扣留不得声称「已确认
// 不支持」：那是一个未知状态，说错了就是让用户在换模型和等待之间做错选择。
func TestF379ProbeWindowMessageDoesNotClaimBlind(t *testing.T) {
	ResetVisionState("")
	defer ResetVisionState("")
	cfg := f379Cfg("f379-probe-msg")
	key := VisionKey(cfg)
	path := "/w/uploads/probe-msg.png"
	MarkVisionUnsupported(key)
	ageVisionVerdict(key, time.Now().Add(-(f379DecayTTL + time.Minute)))

	ctx := WithTurnImages(t.Context(), []TurnImage{f379Image(path)})
	p := &openaiProvider{cfg: cfg}
	req := CompletionRequest{Messages: f379Turn(path)}

	// 第 1 次：开窗，带图。
	if _, out, _ := p.buildBodyCtx(ctx, req, false); out.Attached != 1 {
		t.Fatalf("第一次应获得探针窗口，attached=%d", out.Attached)
	}
	// 第 2 次：窗口内扣留，文案不得说「已确认不支持」。
	raw, out, err := p.buildBodyCtx(ctx, req, false)
	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	if out.Attached != 0 {
		t.Fatalf("窗口内第二次仍带图（attached=%d）", out.Attached)
	}
	body := string(raw)
	if strings.Contains(body, "已确认不支持图片输入") {
		t.Fatalf("探针窗口内（状态其实是 unknown）却声称「已确认不支持」:\n%s", body)
	}
	if !strings.Contains(body, "复测") {
		t.Fatalf("窗口内扣留没有说明原因（复测中）:\n%s", body)
	}
}

// TestF379ProbeWindowLapses — 窗口必须会失效。否则一次在 500/超时中死掉的探针
// 会让这个模型永久停在 unknown-但-不发图 的状态 —— 那等于用另一种方式重建了
// 「无恢复途径」。
func TestF379ProbeWindowLapses(t *testing.T) {
	ResetVisionState("")
	defer ResetVisionState("")
	cfg := f379Cfg("f379-window-lapse")
	key := VisionKey(cfg)
	path := "/w/uploads/lapse.png"
	MarkVisionUnsupported(key)
	ageStamp := time.Now().Add(-(f379DecayTTL + time.Minute))
	ageVisionVerdict(key, ageStamp)

	ctx := WithTurnImages(t.Context(), []TurnImage{f379Image(path)})
	p := &openaiProvider{cfg: cfg}
	req := CompletionRequest{Messages: f379Turn(path)}

	if _, out, _ := p.buildBodyCtx(ctx, req, false); out.Attached != 1 {
		t.Fatalf("第一次应获得探针窗口，attached=%d", out.Attached)
	}
	// 手动把窗口拨到过期：等价于「探针在窗口内没有得出任何结论」。
	f379AgeProbeWindow(t, key, visionProbeWindow+time.Minute)
	if _, out, err := p.buildBodyCtx(ctx, req, false); err != nil {
		t.Fatalf("buildBody: %v", err)
	} else if out.Attached != 1 {
		t.Fatal("探针窗口过期后不得永远扣留 —— 否则等于重建了「无恢复途径」")
	}
}

// TestF379LearnedVerdictClosesProbe — 探针得出答案后，窗口必须关闭：
//   - 200（supported）⇒ 之后每次都带图，不再有窗口限制；
//   - 再次被拒 ⇒ 重新标 unsupported 并重新计时（下一次复测是 24h 之后）。
func TestF379LearnedVerdictClosesProbe(t *testing.T) {
	ResetVisionState("")
	defer ResetVisionState("")
	cfg := f379Cfg("f379-probe-closed")
	key := VisionKey(cfg)
	path := "/w/uploads/closed.png"
	MarkVisionUnsupported(key)
	ageVisionVerdict(key, time.Now().Add(-(f379DecayTTL + time.Minute)))

	ctx := WithTurnImages(t.Context(), []TurnImage{f379Image(path)})
	p := &openaiProvider{cfg: cfg}
	req := CompletionRequest{Messages: f379Turn(path)}

	if _, out, _ := p.buildBodyCtx(ctx, req, false); out.Attached != 1 {
		t.Fatalf("第一次应获得探针窗口，attached=%d", out.Attached)
	}
	// 探针成功 ⇒ supported ⇒ 窗口关闭，后续每次都带图。
	MarkVisionSupported(key)
	for i := 0; i < 3; i++ {
		if _, out, err := p.buildBodyCtx(ctx, req, false); err != nil {
			t.Fatalf("buildBody: %v", err)
		} else if out.Attached != 1 {
			t.Fatalf("探针成功后第 %d 次仍扣留（attached=%d）", i+2, out.Attached)
		}
	}
	if s := VisionStateOf(key); s != VisionSupported {
		t.Fatalf("state = %q，want supported", s)
	}
}

// TestF379ResetStillImmediate — 衰减不是替代品：立即重置的路径仍在，且必须
// 同时清掉时间戳（否则「重置后立刻又判定过期/未过期」会读到一个陈旧时刻）。
func TestF379ResetStillImmediate(t *testing.T) {
	ResetVisionState("")
	defer ResetVisionState("")
	key := VisionKey(f379Cfg("f379-reset-immediate"))
	MarkVisionUnsupported(key)
	ResetVisionState(key)
	if s := VisionStateOf(key); s != VisionUnknown {
		t.Fatalf("重置后 = %q，want unknown", s)
	}
	// supported 也不得残留时间戳语义：重置后重新标记就应是新时刻。
	MarkVisionSupported(key)
	if s := VisionStateOf(key); s != VisionSupported {
		t.Fatalf("重新标记后 = %q，want supported", s)
	}
}

func f379Cfg(model string) Config {
	return Config{Format: FormatOpenAI, BaseURL: "http://f379.test", Model: model}
}

func f379Turn(path string) []Message {
	return []Message{UserText("看图\n\n【用户上传的附件】(绝对路径)：\n- " + path)}
}

func f379Image(path string) TurnImage {
	return TurnImage{Path: path, MediaType: ImagePNG, Data: f379PNG, Size: 88}
}

// f379PNG 与既有套件同一份 1x1 PNG 夹具。
const f379PNG = tinyPNGB64

// f379AgeProbeWindow rewrites when key's probe window opened (tests only), so the
// "probe died without a verdict" case can be exercised without waiting 2 minutes.
func f379AgeProbeWindow(t *testing.T, key string, age time.Duration) {
	t.Helper()
	visionRegistry.Lock()
	defer visionRegistry.Unlock()
	if _, ok := visionRegistry.probeAt[key]; !ok {
		t.Fatalf("key %q 没有探针窗口可拨", key)
	}
	visionRegistry.probeAt[key] = time.Now().Add(-age)
}
