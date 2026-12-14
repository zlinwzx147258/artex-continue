package agent

import (
	"context"
	"os"
	"strings"
	"testing"
)

// R392 Q2/P1 · `stats.Noop()` 必须读到 major 内部**同一个** stats 对象。
//
// 上一批的变异实验暴露了一个真实的守护缺口（ocr-b40 的 M3）：把 `major()` 里的
// `stats := roundStatsFrom(ctx)` 改成 `stats := newRoundStats("major")`，
// **5 条 F391 测试全绿**。
//
// 为什么危险：那样改之后，`OnPlannerRound` 里 `stats.Noop()` 读的是**外层**那个对象，
// 而 major 往**新对象**上写 noop —— 退避永远不会被装上，整个 F391 修复静默失效，
// 而测试一片绿。这与第四十批「闸门零触发」是同一类缺陷：**接线错误无法被逐个
// 单元测试发现**，因为每个单元单独看都正确。

// ① ctx 传递链上的指针同一性。
//
// 这是接线的一半：withRoundStats 存进去的必须就是 roundStatsFrom 取出来的。
// 如果有人在中间插一层拷贝，这里立刻红。
func TestR392RoundStatsIdentityThroughContext(t *testing.T) {
	stats := newRoundStats("major")
	ctx := withRoundStats(context.Background(), stats)

	got := roundStatsFrom(ctx)
	if got != stats {
		t.Fatal("roundStatsFrom(withRoundStats(ctx, s)) 必须返回同一个指针")
	}

	// 通过 ctx 取到的对象改状态，外部必须看得见 —— 这正是 major 向外层汇报的通道。
	got.setNoop()
	if !stats.Noop() {
		t.Fatal("经 ctx 修改后外部 stats 看不到 noop：两者不是同一对象")
	}
}

// ② 源码级守卫：major() 必须用 roundStatsFrom，不得自建 stats。
//
// 第 ① 条只能证明 ctx 机制本身正确，**不能**证明 major 用了它 —— 而失败模式恰恰
// 就是「major 里那一行被改成 newRoundStats」。这条守卫直接读源码，把那个改动钉死。
//
// 这是源码断言而不是行为断言，刻意为之：行为断言需要真实 PG（ExplorationStore），
// 而单元测试环境没有 DB（每轮都打印 NO DATABASE CONFIGURED）。用一个脆弱的
// DB 依赖去守一个一行的改动不划算；直接断言那一行存在，简单且不可能静默失效。
//
// ⚠️ 已知局限（实测，不要误以为它能挡变异法）：`os.ReadFile` 读的是**磁盘上的原始
// 文件**，`go test -overlay` 只影响编译器，所以用 overlay 注入「把 roundStatsFrom
// 换成 newRoundStats」这个变异时，本守卫**仍然看到未变异的源码并通过**。
// 换句话说：本守卫防的是「有人真的改了仓库里的那一行并提交」，不防 overlay 变异。
// R392 实测确认了这一点（M1 变异下 R392 仍 ok）—— 如实记录，避免下一个人把它当成
// 变异可检出的守护。
func TestR392MajorUsesRoundStatsFromContext(t *testing.T) {
	src, err := os.ReadFile("compaction.go")
	if err != nil {
		t.Fatalf("读 compaction.go 失败: %v", err)
	}
	s := string(src)

	// 定位 major 函数体起点，避免匹配到别的函数的同名行。
	const majorSig = "func (c *Compactor) major(ctx context.Context, ts *db.ExplorationStore) {"
	i := strings.Index(s, majorSig)
	if i < 0 {
		t.Fatalf("找不到 %q —— 函数签名变了，请更新本守卫", majorSig)
	}

	// 只取函数体开头的一段（stats 赋值一定在最前面几行内）。
	body := s[i:]
	if len(body) > 1200 {
		body = body[:1200]
	}

	if !strings.Contains(body, "stats := roundStatsFrom(ctx)") {
		t.Fatal("major() 开头必须是 `stats := roundStatsFrom(ctx)`。\n" +
			"若改成 newRoundStats(...)，noop 会写到另一个对象上：" +
			"OnPlannerRound 永远装不上退避，F391 静默失效，而 F391 的 5 条测试仍然全绿。")
	}
	if strings.Contains(body, "stats := newRoundStats(") {
		t.Fatal("major() 不得自建 stats —— 那会切断与调用方共享的 noop 通道")
	}
}

// ③ minor() 的 handoff 必须查退避（R392 P1-1）。
//
// 生产实证：02:53:14 装退避，03:01:25（8分11秒后，仍在 10 分钟窗口内）又跑了一次 major，
// 日志 `mode=minor→major`。原因是 minor() 末尾直接调 `c.major(ctx, ts)`，绕过了
// OnPlannerRound 里的 `majorBackedOff` 检查。
//
// 这条同样是源码守卫：handoff 在 minor 尾部，单元测试要触达它需要真实矿脉图。
func TestR392MinorHandoffHonorsBackoff(t *testing.T) {
	src, err := os.ReadFile("compaction.go")
	if err != nil {
		t.Fatalf("读 compaction.go 失败: %v", err)
	}
	s := string(src)

	// handoff 的独特特征：ActiveDigests() 判 c.m 之后调 major。
	const handoffIdx = "if ad, e := ts.ActiveDigests(); e == nil && len(ad) >= c.m {"
	i := strings.Index(s, handoffIdx)
	if i < 0 {
		t.Fatalf("找不到 handoff 判据 %q —— 结构变了，请更新本守卫", handoffIdx)
	}

	// R394 P2-2 · 按「下一个函数定义」截断，不要用固定字节数。
	//
	// 原来写的是 `if len(body) > 2000 { body = body[:2000] }`，但 handoff 签名与
	// `major` 签名相距只有 1427 字节 —— 2000 的窗口必然跨进 `major()` 的函数体，
	// 于是这条守卫靠巧合成立（它匹配到的 `majorBackedOff` 可能来自下一个函数）。
	// R393 的 P2-1 实测了这个数字，本批修掉。
	body := s[i:]
	if next := strings.Index(body, "\nfunc "); next >= 0 {
		body = body[:next]
	}

	if !strings.Contains(body, "majorBackedOff") {
		t.Fatal("minor() 的 major handoff 没有查 majorBackedOff —— " +
			"这是生产实测到的绕过口：退避装了 8 分钟后 handoff 又把 major 拖起来了。\n" +
			"`activeDigests >= c.m` 与 `uncompressed >= c.n` 在这个任务上是恒真的，" +
			"所以只要 minor 有活，每轮都会拖起 major，退避在主要路径上形同虚设。")
	}
}
