package agent

// F199 回归守卫 —— 真因 C（F195 里最难定位的那一层）：insert_assets 的批内失败
// 此前从不体现在 is_error 上。
//
// F195 实测：`port is required` 命中 9 次调用、共拒绝 20 个 item，单次最多 7 条全灭，
// **但 is_error=false** —— 模型只看到一段 `{results:..., errors:[...]}` 的普通文本，
// 与「全部成功」没有任何区别，于是判定自己写完了，转手去调 record_fact 且不再重试
// （work#9：00:41 被拒 → 00:41:34 转 record_fact → 之后零重试；work#27/#30 同）。
// 同时批内错误只进 activity.Detail、不进启动日志，运维侧同样查不到。
//
// 结论：模型看不到错误，就永远学不会修正。这不是文案问题，是 IsError 语义问题。
// 修法：只要本次调用有任何一条没写成功（硬错误/闸门拒绝），或存在软错误（资产已入库
// 但来源/范围副作用失败），就返回 actool.Errorf(...) → IsError=true，并在正文里带上
// failed/hint，明确告诉模型「不要当成功、按 index 只重发失败项」。
//
// 全批成功时 IsError 仍必须是 false —— 否则每批都红，错误信号会被自己稀释掉。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// f199CallInsertAssetsRaw returns the raw actool Result (not just the decoded body),
// because the whole point of this fix is the IsError flag that sits outside the JSON.
func f199CallInsertAssetsRaw(t *testing.T, ts *ToolSet, payload any) (body map[string]any, isError bool, text string) {
	t.Helper()
	raw, _ := json.Marshal(payload)
	res, err := ts.insertAssets().Call(context.Background(), raw, nil)
	if err != nil {
		t.Fatalf("insertAssets Call error (工具不应返回 Go error): %v", err)
	}
	text = res.Flatten()
	if err := json.Unmarshal([]byte(text), &body); err != nil {
		t.Fatalf("result 正文应为可解析 JSON: %v\nraw: %s", err, text)
	}
	return body, res.IsError, text
}

// TestF199PartialFailureIsError 是本修复的红/绿驱动。
//
// 红（修前）：一个合法 subdomain + 一个非法 type，返回 errors[] 非空但 IsError=false，
// 模型会把整批当成成功。
// 绿（修后）：同一输入 IsError=true，且正文含 failed/hint 指向失败下标。
func TestF199PartialFailureIsError(t *testing.T) {
	d := testDB(t)
	defer d.Close()

	ts := NewToolSet(nil, "")
	ts.SetAssetStore(d.Assets(), d.Companies())
	defer d.Exec(`DELETE FROM assets WHERE domain IN ('f199-ok.f199-iserror.example','f199-side.f199-iserror.example')`)

	body, isError, text := f199CallInsertAssetsRaw(t, ts, map[string]any{
		"assets": []any{
			map[string]any{"type": "subdomain", "domain": "f199-ok.f199-iserror.example",
				"record_type": "A", "record_value": []string{"203.0.198.31"}},
			map[string]any{"type": "not_a_type", "domain": "f199-side.f199-iserror.example"},
		},
	})

	results, _ := body["results"].([]any)
	errs, _ := body["errors"].([]any)
	if len(results) != 1 || len(errs) != 1 {
		t.Fatalf("前提不成立：期望 1 成功 + 1 失败，实际 results=%d errors=%d (%s)", len(results), len(errs), text)
	}
	if !isError {
		t.Fatal("F199 红：批内有失败却 IsError=false —— 模型会把它当成功，" +
			"正是「被拒后转调 record_fact 且不再重试」的成因")
	}
	// 部分成功的结果必须仍然保留，模型据此知道哪条已写、不必重发。
	failed, _ := body["failed"].(float64)
	if int(failed) != 1 {
		t.Errorf("failed 应为 1，实际 %v（正文 %s）", body["failed"], text)
	}
	hint, _ := body["hint"].(string)
	if !strings.Contains(hint, "不要当作已成功") {
		t.Errorf("hint 必须明确告诉模型「不要当作已成功」，实际: %q", hint)
	}
	t.Logf("F199 绿：部分失败 → IsError=true，results=1 errors=1 failed=1，hint=%q", hint)
}

// TestF199AllSuccessStaysNotError 反面对照：修好后全批成功不能变成 IsError=true，
// 否则「错误」这个信号每批都出现，等于没有信号。
func TestF199AllSuccessStaysNotError(t *testing.T) {
	d := testDB(t)
	defer d.Close()

	ts := NewToolSet(nil, "")
	ts.SetAssetStore(d.Assets(), d.Companies())
	defer d.Exec(`DELETE FROM assets WHERE domain IN ('f199-pure1.f199-iserror.example','f199-pure2.f199-iserror.example')`)

	body, isError, text := f199CallInsertAssetsRaw(t, ts, map[string]any{
		"assets": []any{
			map[string]any{"type": "subdomain", "domain": "f199-pure1.f199-iserror.example",
				"record_type": "A", "record_value": []string{"203.0.198.32"}},
			map[string]any{"type": "subdomain", "domain": "f199-pure2.f199-iserror.example",
				"record_type": "A", "record_value": []string{"203.0.198.33"}},
		},
	})
	results, _ := body["results"].([]any)
	errs, _ := body["errors"].([]any)
	if len(results) != 2 || len(errs) != 0 {
		t.Fatalf("前提不成立：results=%d errors=%d (%s)", len(results), len(errs), text)
	}
	if isError {
		t.Error("全批成功时 IsError 必须为 false（否则错误信号每批都亮，等于失效）")
	}
	if _, ok := body["failed"]; ok {
		t.Errorf("全批成功不应出现 failed 字段: %s", text)
	}
}

// TestF199UnknownPortServiceDoesNotBlockBatch 把真因 B 和真因 C 连起来：
// F195 的真实场景是「一条非 HTTP 服务缺端口，整批全灭」。修好后：
//   · 该 service 不再被拒（port 未知可接受）；
//   · 同批其它条目照常写入；
//   · 整批成功 → IsError=false（没有失败就不该报错）。
func TestF199UnknownPortServiceDoesNotBlockBatch(t *testing.T) {
	d := testDB(t)
	defer d.Close()

	ts := NewToolSet(nil, "")
	ts.SetAssetStore(d.Assets(), d.Companies())
	defer d.Exec(`DELETE FROM assets WHERE domain IN ('f199-np.f199-iserror.example','f199-np2.f199-iserror.example')`)

	body, isError, text := f199CallInsertAssetsRaw(t, ts, map[string]any{
		"assets": []any{
			map[string]any{"type": "service", "domain": "f199-np.f199-iserror.example",
				"service_name": "ssh"}, // 无 url、无 port —— F195 里被判死的那一条
			map[string]any{"type": "subdomain", "domain": "f199-np2.f199-iserror.example",
				"record_type": "A", "record_value": []string{"203.0.198.34"}},
		},
	})
	results, _ := body["results"].([]any)
	errs, _ := body["errors"].([]any)
	if len(errs) != 0 {
		t.Fatalf("F199：无端口的非 HTTP 服务不应产生错误，实际 errors=%v (%s)", errs, text)
	}
	if len(results) != 2 {
		t.Fatalf("两条都应写入，实际 results=%d (%s)", len(results), text)
	}
	if isError {
		t.Error("没有失败时 IsError 必须为 false")
	}
	t.Logf("F199 绿：无端口 service + 同批 subdomain 均写入，errors 为空，IsError=false")
}