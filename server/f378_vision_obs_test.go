package server

import (
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// =============================================================================
// F378 · R377 缺口的 server 侧红/绿。
//
// llm 侧已经证明「直传/扣留」有信号（f378_vision_observability_test.go）。这里补
// 两件事，都是 server 才有能力看见的：
//
//  ① 宿主侧的漏斗：用户附了 2 张图，但【一张都不能直传】（BMP/超限/不可读）。
//     这些图根本到不了 applyTurnImages —— turnImages 在更早的地方就把它们退成了
//     note，于是适配器没有任何图片可报告，llm 侧因此【理所当然地静默】。没有这条
//     宿主日志，"附件从来没变成像素"在生产里就完全不可见。
//  ② /api/health 的 vision 键：R377 的原话就是 health 里看不到能力表。
//
// 修前：health 无 vision 键、不支持的附件 0 行日志。
// =============================================================================

// f378LogCapture 捕获标准日志（log 是进程全局的，必须串行化）。
var f378LogCaptureMu sync.Mutex

type f378LogWriter struct {
	mu  *sync.Mutex
	buf *[]string
}

func (w f378LogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	*w.buf = append(*w.buf, strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

func f378Capture(t *testing.T) func() []string {
	t.Helper()
	f378LogCaptureMu.Lock()
	var mu sync.Mutex
	var lines []string
	prev := log.Writer()
	prevFlags := log.Flags()
	log.SetFlags(0)
	log.SetOutput(f378LogWriter{mu: &mu, buf: &lines})
	return func() []string {
		log.SetOutput(prev)
		log.SetFlags(prevFlags)
		mu.Lock()
		defer mu.Unlock()
		out := append([]string(nil), lines...)
		f378LogCaptureMu.Unlock()
		return out
	}
}

func f378VisionOnly(lines []string) []string {
	var out []string
	for _, l := range lines {
		if strings.Contains(l, "[vision]") {
			out = append(out, l)
		}
	}
	return out
}

// f378HealthGateOff 造一个 dbAware=off 的闸门：health 的既有语义（ok 恒 true）与
// 生产默认路径一致，测 /api/health 的新增键时不需要 Manager/DB。与 f280 的
// TestF280OffModeIsLegacy 用同一套构造，避免另起一套。
func f378HealthGateOff(t *testing.T) *dbGate {
	t.Helper()
	p := newF271Pinger()
	return f271Gate(t, p, dbAwareOff, 1)
}

// -----------------------------------------------------------------------------
// ① 宿主侧漏斗：附件存在但可直传 0 张 ⇒ 必须说「可直传 0 张」。
//
// 红（修前）：全静默 —— 用户看到附件卡片，模型看到的是纯文本，日志里什么都没有。
// 绿（修后）：一行点名 scope/profile 与"可直传 0 张"。
// -----------------------------------------------------------------------------
func TestF378HostLogsWhenNoAttachmentBecamePixels(t *testing.T) {
	dir := t.TempDir()
	// BMP 是 Read 也打不开的容器 ⇒ attachmentKind 直接判 attUnsupportedImage，
	// turnImages 连 note 都不产生，一张都到不了适配器。
	bmp := writeFixture(t, dir, "shot.bmp", f182UnsupportedFixtures()["pic.bmp"])
	txt := writeFixture(t, dir, "notes.txt", []byte("hello"))

	atts := []chatAttachment{attFor(bmp, 54), attFor(txt, 5)}
	imgs := turnImages(atts, dir)
	if len(imgs) != 0 {
		t.Fatalf("前提不成立：BMP/txt 不该产生可直传图片，得到 %d", len(imgs))
	}

	flush := f378Capture(t)
	visionLogHostTurn("conv-7", "3", len(atts), imgs)
	lines := f378VisionOnly(flush())

	if len(lines) != 1 {
		t.Fatalf("期望 1 行宿主漏斗日志，得到 %d 行: %v", len(lines), lines)
	}
	line := lines[0]
	for _, want := range []string{"scope=conv-7", "profile=3", "收到 2 张附件", "可直传 0 张"} {
		if !strings.Contains(line, want) {
			t.Fatalf("日志缺少 %q:\n%s", want, line)
		}
	}
}

// 真正的图片 + 一张不可直传的：必须报出"几张备好了像素"，而不是笼统的 2。
func TestF378HostLogsDeliverableCount(t *testing.T) {
	dir := t.TempDir()
	png := writeFixture(t, dir, "shot.png", f119PNGBytes(t))
	bmp := writeFixture(t, dir, "pic.bmp", f182UnsupportedFixtures()["pic.bmp"])
	atts := []chatAttachment{attFor(png, 88), attFor(bmp, 54)}

	imgs := turnImages(atts, dir)
	flush := f378Capture(t)
	visionLogHostTurn("task-14", "", len(atts), imgs)
	lines := f378VisionOnly(flush())

	if len(lines) != 1 {
		t.Fatalf("期望 1 行，得到 %d: %v", len(lines), lines)
	}
	for _, want := range []string{"scope=task-14", "收到 2 张附件", "1 张已备好像素"} {
		if !strings.Contains(lines[0], want) {
			t.Fatalf("日志缺少 %q:\n%s", want, lines[0])
		}
	}
}

// ② 不带附件 ⇒ 宿主侧也完全静默（防刷屏，这条与 llm 侧的静默是对称的）。
func TestF378HostIsSilentWithoutAttachments(t *testing.T) {
	dir := t.TempDir()
	png := writeFixture(t, dir, "shot.png", f119PNGBytes(t))
	imgs := turnImages([]chatAttachment{attFor(png, 88)}, dir)

	flush := f378Capture(t)
	visionLogHostTurn("conv-1", "2", 0, imgs) // 纯文本轮的形态：无附件，但 ctx 上可能残留图
	if lines := f378VisionOnly(flush()); len(lines) != 0 {
		t.Fatalf("没有附件的轮必须静默，得到: %v", lines)
	}
}

// -----------------------------------------------------------------------------
// ③ /api/health 必须有 vision 键，且真实反映登记表。
//
// 红（修前）：health body 里完全没有 vision 键 —— R377 说的「health 里看不到本进程
// 学到的能力表」。
// 绿（修后）：ok/service/version/db 等既有键不变，新增 vision 计数与逐模型行。
// -----------------------------------------------------------------------------
func TestF378HealthExposesVisionRegistry(t *testing.T) {
	llm.ResetVisionState("")
	llm.ResetVisionStats()
	t.Cleanup(func() { llm.ResetVisionState(""); llm.ResetVisionStats() })

	// 造两个已知 verdict（不必走真实流量：能力表本身就要能反映"学到了什么"）。
	llm.MarkVisionSupported("https://gw.example.com|f378-health-a")
	llm.MarkVisionUnsupported("https://blind.example.com|f378-health-b")

	s := f271ServerWithGate(f378HealthGateOff(t))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/health = %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("health 不是 JSON: %v", err)
	}

	// 既有契约不许动（F280/F271 的教训：加键不能改变既有键的含义）。
	for _, k := range []string{"ok", "service", "version"} {
		if _, ok := body[k]; !ok {
			t.Fatalf("既有键 %q 丢了: %v", k, body)
		}
	}

	v, ok := body["vision"].(map[string]any)
	if !ok {
		t.Fatalf("红：health 没有 vision 键 —— R377 的缺口（本进程学到的能力表不可见）: %v", body)
	}
	if v["known"] != float64(2) || v["supported"] != float64(1) || v["unsupported"] != float64(1) {
		t.Fatalf("vision 计数错误: %v", v)
	}
	models, _ := v["models"].([]any)
	if len(models) != 2 {
		t.Fatalf("models 应有 2 行，得到 %d: %v", len(models), v["models"])
	}
}

// health 是匿名端点：vision 对象里不许出现密钥/路径/查询串。
func TestF378HealthVisionIsRedacted(t *testing.T) {
	llm.ResetVisionState("")
	llm.ResetVisionStats()
	t.Cleanup(func() { llm.ResetVisionState(""); llm.ResetVisionStats() })

	llm.MarkVisionSupported("https://user:SEKRET@proxy.example.com/v1/private?key=QSECRET|f378-red")
	s := f271ServerWithGate(f378HealthGateOff(t))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))

	raw := rec.Body.String()
	for _, leak := range []string{"SEKRET", "QSECRET", "/v1/private", "?key="} {
		if strings.Contains(raw, leak) {
			t.Fatalf("匿名 health 泄露了 %q:\n%s", leak, raw)
		}
	}
	if !strings.Contains(raw, "https://proxy.example.com") {
		t.Fatalf("脱敏后应保留 host 以便定位:\n%s", raw)
	}
}
