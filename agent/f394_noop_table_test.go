package agent

import (
	"strings"
	"testing"
)

// R394 P1-0/P1-1 · no-op/退避判定必须是一张**三方表**，而且 supersede 失败那一格
// 必须是「不装退避」。
//
// 缺陷形态（acabd24 实测，ocr 独立命中 + 我复核成立）：
// `stats.setNoop()` 写在 `SupersedeDigests` **之前**：
//
//	if len(toCreate) == 0 { stats.setNoop() }      // ← 先判定
//	if err := ts.SupersedeDigests(stale); err != nil { return }   // ← 然后可能失败
//
// 于是一次**瞬时 DB 错误**（SupersedeDigests 是单事务，抖动就会失败）会被判成 no-op，
// 装上 10 分钟退避 ⇒ 把一次 blip 放大成 10 分钟的压缩停摆。
//
// 更糟的是旧判据让这条路径**不可达**：旧代码要求 `staleNow == 0` 才 setNoop，
// 而 `staleNow == 0` 时 `SupersedeDigests` 直接 `if len(ids)==0 { return nil }` 早退，
// 永远不失败。本批把 stale 从判据里摘掉才让这条路径暴露出来。
//
// 为什么现在能测：判定抽成了纯函数 `decideMajorNoop(toCreate, stale)`。以前它是
// 内联在 `major()` 里的，要测就得造一个真实冷图（ExplorationStore），而 agent 包
// 没有 DB（所有 PG 测试 SKIP）。源码字符串断言做不到这件事——它对「正确」与
// 「错误」两种写法都返回同样的匹配结果。
func TestR394DecideMajorNoopThreeWayTable(t *testing.T) {
	cases := []struct {
		name     string
		toCreate int
		stale    int
		want     bool
		why      string
	}{
		{
			name:     "稳定图：没新块、没 stale → 装退避",
			toCreate: 0, stale: 0, want: true,
			why: "这正是 F391 要治的场景：分组每轮都一样，重推导永远更产不出东西",
		},
		{
			name:     "没新块但有 stale → 仍装退避",
			toCreate: 0, stale: 2, want: true,
			why: "R393 P1-2：只 supersede 的轮次不会让**下一轮**重推导更有产。" +
				"旧代码在这里不装退避，生产实测 5 分 03 秒后 major 又跑",
		},
		{
			name:     "有新块要折 → 不装退避",
			toCreate: 3, stale: 0, want: false,
			why: "真活：这一轮创造了工作，下一轮当然可能还有",
		},
		{
			name:     "有新块且有 stale → 不装退避",
			toCreate: 1, stale: 5, want: false,
			why: "同上；stale 的多少不影响这个结论",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := decideMajorNoop(c.toCreate); got != c.want {
				t.Fatalf("decideMajorNoop(%d) = %v, 期望 %v\n  %s",
					c.toCreate, got, c.want, c.why)
			}
		})
	}
}

// supersede 失败那一格：调用点必须**不**装退避。
//
// 纯函数本身不接收错误（失败时 caller 直接 return，走不到它），所以这一条必须由
// 源码守卫钉住**调用位置**：`decideMajorNoop(...)` 与 `stats.setNoop()` 都必须出现在
// `SupersedeDigests` 的失败 return **之后**。
func TestR394SetNoopHappensAfterSupersede(t *testing.T) {
	src, err := readCompactionSource()
	if err != nil {
		t.Fatalf("读 compaction.go 失败: %v", err)
	}

	// 定位 major() 里的 supersede 调用与其后的 noop 判定。
	supIdx := strings.Index(src, "if err := ts.SupersedeDigests(stale); err != nil {")
	if supIdx < 0 {
		t.Fatalf("找不到 SupersedeDigests 调用点")
	}
	noopIdx := strings.Index(src, "if decideMajorNoop(len(toCreate)) {")
	if noopIdx < 0 {
		t.Fatalf("找不到 decideMajorNoop 调用点（结构变了，请更新本守卫）")
	}

	if noopIdx < supIdx {
		t.Fatal("decideMajorNoop 出现在 SupersedeDigests 之前 —— " +
			"supersede 失败（瞬时 DB 抖动）会被判成 no-op 并装上 10 分钟退避，" +
			"把一次 blip 放大成压缩停摆。判定必须在失败 return 之后。")
	}

	// R395 P2 · 「失败分支里必须有 return」这条检查必须**先去掉注释**再看。
	//
	// 原来的写法是 `strings.Contains(between, "return")`。而这段区间的注释里就有
	// 「A partial failure here is NOT cosmetic…」「recoverable no-op」等文字，其中
	// 含 "return" 的子串（
	//   · "…recoverable no-op: the next round re-derives…" 不含；
	//   · 但 "returns" / "returned" 出现在邻近注释里就会命中）。
	// R395 实测：把真正的 `return` 删掉，检查**仍然通过** —— 守卫被注释骗过。
	//
	// 修法：剥掉行注释与块注释后再找 `return`。这样删掉真 return 一定变红。
	between := src[supIdx:noopIdx]
	if !strings.Contains(stripGoComments(between), "return") {
		t.Fatal("SupersedeDigests 失败分支里没有 return —— 失败后仍会执行 noop 判定。" +
			"（本检查已剥离注释，注释里的 returns/returned 不再能骗过它）")
	}
}

// stripGoComments removes // line comments and /* */ block comments.
//
// 只用于源码守卫的**文本判定**，不追求 Go 词法完备（不处理字符串字面量里的注释符号）。
// 目标是让「注释里恰好含 return」不再冒充真正的 `return` 语句。
func stripGoComments(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inLine, inBlock := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inLine:
			if c == '\n' {
				inLine = false
				b.WriteByte(c)
			}
		case inBlock:
			if c == '*' && i+1 < len(s) && s[i+1] == '/' {
				inBlock = false
				i++
			}
		case c == '/' && i+1 < len(s) && s[i+1] == '/':
			inLine = true
			i++
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			inBlock = true
			i++
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}
