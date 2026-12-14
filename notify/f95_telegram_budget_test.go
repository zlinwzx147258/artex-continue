package notify

import (
	"strings"
	"testing"
)

// F95 regression（OCR Medium `notify/render.go:112-118`，Telegram 路径）：
// packItemCount 的 render 必须返回**真正写出去的文本**，计量才对得上。
//
// 这条审计此前只补上了「条目之间的分隔符 \$NL\$」那一半（见 telegram.go 里
// 「审计 193」的注释）。剩下的一半没修：telegramBatchLine 返回的是**未转义**
// 文本，而正文写下去的是 telegramEscape 之后的结果。Telegram 走 HTML 模式，
// `&`/`<`/`>` 分别膨胀成 `&amp;`/`&lt;`/`&gt;`（5/4/4 个字符），一条名字里
// 带 200 个 `&` 的漏洞在正文里占 1000 个字符，旧计量只数 200 个。
//
// 后果与分隔符那条完全同类、但量级大得多：kept 会远大于真正装得下的条数，
// TruncateHTML 把后半截截掉，而这些条目在投递历史里仍被标记为**已送达**
// ——消息里看不出来、投递历史里也看不出来，漏洞就这么没了。
//
// 修复前：kept 数到全部 6 条，第 4 条之后并不在正文里，下面的断言失败。
// 修复后：kept 只覆盖真正完整写进去的条目，断言成立。
func TestF95TelegramPackMeasuresEscapedText(t *testing.T) {
	const n = 6
	m := Message{Batch: true, WindowMinutes: 30}
	for i := 0; i < n; i++ {
		m.Items = append(m.Items, Item{
			FindingID: int64(i + 1),
			// 每条标题都含 200 个 &，且以序号收尾以便逐条定位。
			Name:     strings.Repeat("&", 200) + "漏洞" + itoa(i+1),
			Severity: "medium",
		})
	}

	body, kept := telegramHTML(m)
	if kept < 1 || kept > n {
		t.Fatalf("kept=%d 越界（应落在 [1,%d]）", kept, n)
	}
	if got := len([]rune(body)); got > telegramTextLimit {
		t.Fatalf("正文 %d 字符超过 Telegram 上限 %d", got, telegramTextLimit)
	}

	// 关键断言：报出来的每一条都必须**真的在正文里**。修复前 kept 会数到 6，
	// 而截断只留下前几条——被截掉的条目会被调用方标记为已送达。
	for i := 0; i < kept; i++ {
		if !strings.Contains(body, telegramEscape(m.Items[i].Title())) {
			t.Fatalf("第 %d 条被报为已送达，但正文里没有它（kept=%d，正文 %d 字符）",
				i+1, kept, len([]rune(body)))
		}
	}
	// 反向确认这个用例真的在考「装不下」：预算若没被撑爆，kept 就等于全部，
	// 上面的循环也就退化成了空操作。
	if kept == n {
		t.Fatalf("用例前提不成立：%d 条全部被计入（kept=%d），说明预算没被转义撑爆", n, kept)
	}
}
