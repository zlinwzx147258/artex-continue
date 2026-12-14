package agent

// F199 回归守卫 —— 真因 A：两个工具都宣称「指纹」。
//
// F195 实测的因果链：work#9 在 00:41 被拒 → 00:41:34 转调 record_fact → 此后不再重试；
// work#27/#30 同样。模型之所以「理直气壮」地转走，是因为两处文案都告诉它 record_fact
// 可以记指纹：
//   · record_fact description：`包括【指纹】/枚举等【正向结论】`
//   · worker 提示词第 239 行：`子域 / service / endpoint / 指纹 / 凭据 等一切资产【本身】`
// 同一「指纹」被两边同时宣称，而 record_fact 的入参成本低一个数量级（只校验 summary），
// 于是模型按成本理性地选了错入口 —— 这是 insert_assets 只有 6.6% 使用率的主因。
//
// 修法（F195 要求【两边都改】，只改一处仍然是模糊的）：
//   · record_fact 侧：把「指纹」从它的列举里去掉，改为「识别过程/结论」，
//     并显式写清「资产属性 → insert_assets；判断/推理/未发现 → record_fact」。
//     ⚠️ 但仍必须允许它记「技术栈识别」这类结论 —— 否则从一个极端跑到另一个极端。
//   · worker 提示词侧：把「指纹」限定为「具体技术栈、组件名+版本」并明确归属
//     insert_assets，同时给 record_fact 加上「不要用它记资产本身」的禁令。
//
// 本文件把「两边都已收紧」钉成不变量：任何人把双宣称加回来，纯 Go 测试立刻失败。

import (
	"strings"
	"testing"
)

// f199RecordFactDesc 从 seed 目录里取 record_fact 的模型可见描述。
// 用 BuiltinToolSeeds（而不是构造 ToolSet）是因为这才是真正落库/上线的一份。
func f199RecordFactDesc(t *testing.T) string {
	t.Helper()
	for _, sd := range BuiltinToolSeeds() {
		if sd.Key == "record_fact" {
			if sd.Desc == "" {
				t.Fatal("record_fact 的 seed 描述为空")
			}
			return sd.Desc
		}
	}
	t.Fatal("BuiltinToolSeeds 里找不到 record_fact")
	return ""
}

// TestF199RecordFactNoLongerClaimsFingerprint 钉住真因 A 的第一半。
func TestF199RecordFactNoLongerClaimsFingerprint(t *testing.T) {
	desc := f199RecordFactDesc(t)

	// 红：旧文案把指纹列进 record_fact 的正向结论。
	if strings.Contains(desc, "包括指纹/枚举等") {
		t.Error("record_fact 描述仍在宣称「包括指纹/枚举等正向结论」—— " +
			"这就是与 insert_assets 的双宣称，模型会按成本继续选错入口")
	}

	// 反过来必须仍然允许「技术栈识别」这类结论（不能从一个极端到另一个极端）。
	if !strings.Contains(desc, "技术栈") && !strings.Contains(desc, "识别过程") {
		t.Error("record_fact 仍须允许记「技术栈识别」类结论，否则会丢掉合法的探索结论")
	}

	// 边界必须显式写出来，且指向 insert_assets。
	if !strings.Contains(desc, "insert_assets") {
		t.Error("record_fact 描述必须显式指向 insert_assets（资产属性归它），否则边界仍模糊")
	}
	if !strings.Contains(desc, "不要用 record_fact") {
		t.Error("record_fact 描述必须含「不要用 record_fact 记资产本身」的禁令")
	}
}

// TestF199WorkerPromptAssignsFingerprintToInsertAssets 钉住真因 A 的第二半。
// F195 明确要求两边都改：只改 record_fact 的描述而留着 worker 提示词里的
// 「指纹 → insert_assets … 一切资产本身」并列句，模型面对的仍然是两份互相竞争的指引。
func TestF199WorkerPromptAssignsFingerprintToInsertAssets(t *testing.T) {
	tmpl := BuiltinPromptSeeds()["worker"]
	if tmpl == "" {
		t.Fatal("worker 提示词 seed 为空")
	}

	// 红：旧的裸「指纹」列举（未限定为具体技术栈/组件）。
	if strings.Contains(tmpl, "endpoint / 指纹 / 凭据") {
		t.Error("worker 提示词仍含旧的裸「指纹」列举（未限定为资产属性）")
	}

	// 绿：指纹必须被限定成「具体技术栈、组件名+版本」这类资产属性。
	if !strings.Contains(tmpl, "指纹（具体技术栈、组件名+版本）") {
		t.Error("worker 提示词须把「指纹」限定为具体技术栈/组件名+版本（资产属性）")
	}

	// 绿：record_fact 一侧必须带「不要用它记资产本身」的禁令。
	if !strings.Contains(tmpl, "不要用 record_fact 记资产本身") {
		t.Error("worker 提示词须明确「不要用 record_fact 记资产本身」")
	}

	// 两边都在：insert_assets 仍是资产入口，record_fact 仍是结论入口。
	if !strings.Contains(tmpl, "insert_assets") || !strings.Contains(tmpl, "record_fact") {
		t.Error("worker 提示词必须同时给出 insert_assets 与 record_fact 两条写回通道")
	}
}

// TestF199InsertAssetsDescClaimsAssets 第三处一致性：insert_assets 自己的描述也要
// 说明「这是资产本身的入口、结论才用 record_fact」，否则模型只看到单边指引。
func TestF199InsertAssetsDescClaimsAssets(t *testing.T) {
	var desc string
	for _, sd := range BuiltinToolSeeds() {
		if sd.Key == "insert_assets" {
			desc = sd.Desc
		}
	}
	if desc == "" {
		t.Fatal("insert_assets 的 seed 描述为空")
	}
	if !strings.Contains(desc, "资产本身") {
		t.Error("insert_assets 描述须点明「这是资产本身的登记入口」")
	}
	if !strings.Contains(desc, "record_fact") {
		t.Error("insert_assets 描述须指向 record_fact（结论走它），否则路由仍是单边说明")
	}
	// F199 同时放宽了 port，描述不能再说「service_name+port」是必填。
	if strings.Contains(desc, "service(非HTTP)→service_name+port") {
		t.Error("insert_assets 描述仍写 port 必填，与 F199 放宽 port 的修复自相矛盾")
	}
	if !strings.Contains(desc, "port 可选") {
		t.Error("insert_assets 描述须说明非 HTTP 服务的 port 可选（未知可省略/填 0）")
	}
}