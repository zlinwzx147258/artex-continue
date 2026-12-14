package agent

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"
)

// R393 P1-1 · `backing off` 这行日志必须**每次重新武装时**都打印，而不是一辈子一次。
//
// 缺陷形态：去重判据用的是「map 里没有这个键」：
//
//	if _, already := c.noopUntil[expID]; !already { log.Printf(...) }
//
// F392 把 `majorBackedOff` 改成纯读之后，除了 `clearMajorNoop` 没有任何路径删除过期
// 条目 —— 于是键**永远在**，`already` 从第二次起恒为 true：
//
//	第 1 次 backing off → 239 字节
//	第 2/3 次           → 0 字节        （R393 实测）
//
// 这摧毁了判断退避是否生效的**唯一**运维信号，而且恰恰发生在「让退避可观测」这一批。
//
// 正确的问法是「窗口还活着吗」，而不是「键在不在」。
func TestR393BackoffLogFiresOnEveryRearm(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	c := NewCompactor(nil, "test")
	const exp int64 = 14

	// ① 第一次：键不存在 ⇒ 必须打印。
	c.noteMajorNoop(exp)
	first := buf.String()
	buf.Reset()
	if !strings.Contains(first, "backing off") {
		t.Fatalf("首次装退避必须打印，实际: %q", first)
	}

	// ② 窗口仍然活着时再次武装：静默（每 10 分钟一行是噪音）。
	c.noteMajorNoop(exp)
	if second := buf.String(); strings.Contains(second, "backing off") {
		t.Fatalf("窗口仍活着时不该重复打印，实际: %q", second)
	}
	buf.Reset()

	// ③ 窗口过期后再次武装：**必须重新打印**。
	// 这是 P1-1 的核心：旧代码在这里静默。
	c.mu.Lock()
	c.noopUntil[exp] = time.Now().Add(-time.Second)
	c.mu.Unlock()

	c.noteMajorNoop(exp)
	third := buf.String()
	if !strings.Contains(third, "backing off") {
		t.Fatal("窗口过期后重新武装必须打印 —— 否则退避是否生效完全不可观测" +
			"（旧代码去重判据是「键不存在」，纯读改造后键永不删除 ⇒ 一辈子只打印一次）")
	}
}

// R393 P1-2 · 「只 supersede、没 fold」的轮次也必须算 no-op。
//
// 生产否证（2026-11-23 03:43–03:48）：
//
//	03:43:05  major exp=14  folded=0  sup=2  att=573
//	03:48:08  major exp=14  folded=7      ← 5分03秒后又跑，仍在 10 分钟窗口内
//
// 那轮没创建任何 digest，但顺手 supersede 了 2 个 stale digest，于是
// `staleNow != 0` ⇒ setNoop 被跳过 ⇒ clearMajorNoop 把退避拆了。
//
// 错在把两个问题混为一谈：
//
//	「这一轮产出工作了吗？」   → supersede 一个 stale digest **是**工作
//	「下一轮会产出工作吗？」   → 只 supersede 的轮次不会让下一次重推导更有产
//
// 退避回答的是**第二个**问题。
func TestR393NoopIgnoresStaleCount(t *testing.T) {
	// 这个测试用源码断言，因为触发 setNoop 需要真实冷图（ExplorationStore）。
	//
	// 失败模式是一行：`if staleNow == 0 { stats.setNoop() }`。用源码断言可以直接
	// 钉住「不得以 staleNow 为条件」，而不必造一个完整的矿脉图。
	src, err := readCompactionSource()
	if err != nil {
		t.Fatalf("读 compaction.go 失败: %v", err)
	}

	// R394 · no-op 判定已抽成纯函数 `decideMajorNoop`，锚点随之更新。
	//
	// 这次重构没有削弱本守卫的目的（「不得以 stale 为条件」）：调用点现在长这样 ——
	//	if decideMajorNoop(len(toCreate)) { stats.setNoop() }
	// 其中 stale 只作为参数传入，不参与条件。下面同时检查调用点与纯函数本身。
	const anchor = "if decideMajorNoop(len(toCreate)) {"
	i := strings.Index(src, anchor)
	if i < 0 {
		t.Fatalf("找不到 no-op 判定块 %q —— 结构变了，请更新本守卫", anchor)
	}
	body := src[i:]
	if next := strings.Index(body, "\nfunc "); next >= 0 {
		body = body[:next]
	}

	if strings.Contains(body, "staleNow == 0") {
		t.Fatal("no-op 判定仍以 staleNow 为条件 —— 生产实测：只 supersede 的轮次会拆掉退避，" +
			"5 分钟后 major 又跑。退避应该只问「下一轮会更有产吗」，而只 supersede 不会。")
	}
	if !strings.Contains(body, "stats.setNoop()") {
		t.Fatal("no-op 判定块里找不到 stats.setNoop() —— 退避永远不会被装上")
	}

	// 反向：纯函数本身不得让 stale 参与判定（可以收参数，但条件里不能有它）。
	const sig = "func decideMajorNoop(toCreate int) bool {"
	j := strings.Index(src, sig)
	if j < 0 {
		t.Fatalf("找不到 decideMajorNoop 定义 —— 结构变了，请更新本守卫")
	}
	fn := src[j:]
	if next := strings.Index(fn, "\n}"); next >= 0 {
		fn = fn[:next+2]
	}
	for _, bad := range []string{"stale ==", "stale >", "stale >=", "stale !="} {
		if strings.Contains(fn, bad) {
			t.Fatalf("decideMajorNoop 用 stale 参与判定（命中 %q）—— 只 supersede 的轮次不该拆退避：\n%s", bad, fn)
		}
	}
}
