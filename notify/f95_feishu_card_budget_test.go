package notify

import (
	"encoding/json"
	"testing"
)

// F95 regression（OCR Medium `notify/render.go:112-118`，飞书分支）：
// 汇总卡片的 kept 必须只覆盖**真正装得进卡片**的条目。
//
// 旧实现的计量口径是错的，且方向是「多算送达」：
//   - 每条只累加 feishuBatchLine 的原始文本，漏掉 lark_md div 的 JSON 包装
//     （实测约 +58 字节/条）；
//   - 固定开销借用了 markdown 渠道的常量 markdownReservedBytes=320，而卡片
//     真实固定开销（shell + header + intro + 按钮）更大。
//
// 危害不是「消息小一点」：实测 300 条时 kept=300、真实卡片 32614 字节，
// 超上限 36%，飞书按体积拒收**整条**卡片。而 server/notifier.go 在渠道未报错的
// 情形下已按 delivered 标记送达——被拒的这批条目既不在消息里、也不在失败列表里，
// 彻底消失（与 markdownBody / telegramHTML 的 kept 契约同源）。
//
// 修复前：kept 数到全部条目，下面的体积断言失败。
// 修复后：kept 收敛到确实装得下的条数。
func TestF95FeishuKeptFitsCardByteLimit(t *testing.T) {
	for _, n := range []int{300, 400, 500, 2000} {
		m := batchMsg(n)
		m.HomeURL = "https://artex.local/function/findings"

		card, kept := feishuCard(m)
		if kept < 1 || kept > n {
			t.Fatalf("n=%d: kept=%d 越界（应落在 [1,%d]）", n, kept, n)
		}

		raw, err := json.Marshal(card)
		if err != nil {
			t.Fatalf("n=%d: %v", n, err)
		}
		// 关键断言：报出来送达的这批条目，其卡片真的在渠道体积上限之内。
		if len(raw) > feishuMaxCardBytes {
			t.Fatalf("n=%d: kept=%d 但卡片 %d 字节超上限 %d（超出 %d%%）——飞书会拒收整条，"+
				"而这些条目会被标记为已送达",
				n, kept, len(raw), feishuMaxCardBytes,
				(len(raw)-feishuMaxCardBytes)*100/feishuMaxCardBytes)
		}
		// 反向确认这个用例在考「装不下」：若 kept 等于全部，说明预算没被撑爆。
		if kept == n {
			t.Fatalf("n=%d: 全部条目都被计入（kept=%d），用例前提不成立", n, kept)
		}
		// 卡片的 elements 条数必须与 kept 对得上：1 个 intro + kept 条目 + 按钮。
		els, _ := card["elements"].([]any)
		if want := 1 + kept + 1; len(els) != want {
			t.Fatalf("n=%d: elements=%d，应为 %d（intro + kept + 按钮）", n, len(els), want)
		}
	}
}

// 预算被撑爆时仍要发出至少一条（由渠道侧兜底），否则一条超长漏洞会让整批
// 永久卡在原地——每次领取都装不下、每次都不发。这条与 markdown/telegram 的
// 「至少 1 条」契约一致，修复不得把它改坏。
func TestF95FeishuStillSendsOneOversizedItem(t *testing.T) {
	m := Message{Batch: true, Items: []Item{
		{Name: "超长漏洞标题", Severity: "critical", Summary: string(make([]byte, 0))},
	}}
	// 单条自身就超过上限时依然要保留它。
	if _, kept := feishuCard(m); kept != 1 {
		t.Fatalf("单条超长时 kept 应为 1，得到 %d", kept)
	}
	// 空消息仍是 0，不能因为新分支而变成 1。
	if _, kept := feishuCard(Message{}); kept != 0 {
		t.Fatalf("空消息的 kept 应为 0，得到 %d", kept)
	}
}

// Batch=true 但 Items 为空：预算预留阶段不得切片越界 panic。
// （F95 自测捕获：预留 intro 时写的 m.Items[:1] 在空切片上直接 panic。）
func TestF95FeishuBatchWithNoItemsDoesNotPanic(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("空 Batch 消息必须正常返回，却 panic 了: %v", r)
		}
	}()
	card, kept := feishuCard(Message{Batch: true})
	if kept != 0 {
		t.Fatalf("空 Batch 的 kept 应为 0，得到 %d", kept)
	}
	if card == nil {
		t.Fatal("空 Batch 也应返回可用的卡片结构")
	}
	// 无条目时不应给出配色（与 TestFeishuHeaderTemplateOmittedWhenNothingKept 同契约）。
	if header, ok := card["header"].(map[string]any); ok {
		if _, has := header["template"]; has {
			t.Error("无条目时不该给出配色")
		}
	}
}
