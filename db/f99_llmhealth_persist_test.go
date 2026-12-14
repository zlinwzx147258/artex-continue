package db

import (
	"strings"
	"testing"
	"time"
)

// =====================================================================
// F99 · 缺口 B —— SaveLLMHealth 的字段级实证（R58 §1.4）
//
// R58：server_logs 里 93 条 invalid byte sequence，全部来自 [llmpool] 熔断状态
// 落库失败 → 93 次熔断器状态写入被丢弃，不可恢复。
//
// F50 已给 LastError 加了 utf8Clean。本文件把它钉成**实证**并覆盖同一 INSERT
// 上的真实序列：last_at 排序守卫意味着同一次 INSERT 既可能携带本次的 last_error，
// 也可能携带**上一次**写入留下的文本，所以「所有 TEXT 列都清洗」是必要条件。
// =====================================================================

// TestF99SaveLLMHealthCleansEveryTextColumn 直接注入含 NUL 的 last_error（正是
// R58 观测到的失败形态），断言写入**不丢**且值确实落库。
func TestF99SaveLLMHealthCleansEveryTextColumn(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	profileID := seedLLMProfile(t, d, "zz_f99_health_nul")
	_ = d.ClearLLMHealth(profileID)

	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	// 真实形态：provider 报错文本里嵌了被截断的响应体，带一个 NUL 字节。
	poisoned := "circuit open: 429 \x00invalid byte sequence"
	h := LLMHealth{ProfileID: profileID, Fails: 2, Trips: 1, LastError: poisoned, LastAt: base}
	if err := d.SaveLLMHealth(h); err != nil {
		t.Fatalf("含 NUL 的 LastError 落库失败（正是 R58 的 93 次丢失）: %v", err)
	}

	var got string
	var fails, trips int
	if err := d.QueryRow(`SELECT fails,trips,last_error FROM llm_profile_health WHERE profile_id=$1`, profileID).
		Scan(&fails, &trips, &got); err != nil {
		t.Fatalf("状态未落库: %v", err)
	}
	if fails != 2 || trips != 1 {
		t.Fatalf("数值列丢失: fails=%d trips=%d", fails, trips)
	}
	if strings.ContainsRune(got, 0) {
		t.Fatalf("NUL 未被清洗，仍留在列里: %q", got)
	}
	if !strings.Contains(got, "circuit open") || !strings.Contains(got, "invalid byte sequence") {
		t.Fatalf("清洗把有效内容也删掉了: %q", got)
	}

	// 第二条：last_at 更晚，但携带**同样带 NUL**的报错文本。守卫放行 → 必须落库。
	// 这条是「同一次 INSERT 也可能写入上一次的文本」的对应面：只要 LastError 是
	// 唯一清洗点，任何新增 TEXT 列都会重新打开这个洞。
	again := LLMHealth{ProfileID: profileID, Fails: 0, Trips: 2,
		LastError: "recovered \x00after retry", LastAt: base.Add(time.Minute)}
	if err := d.SaveLLMHealth(again); err != nil {
		t.Fatalf("第二次（更新）写入失败: %v", err)
	}
	if err := d.QueryRow(`SELECT fails,trips,last_error FROM llm_profile_health WHERE profile_id=$1`, profileID).
		Scan(&fails, &trips, &got); err != nil {
		t.Fatalf("第二次读取失败: %v", err)
	}
	if fails != 0 || trips != 2 {
		t.Fatalf("更新未生效: fails=%d trips=%d", fails, trips)
	}
	if strings.ContainsRune(got, 0) {
		t.Fatalf("更新路径同样必须清洗 NUL，实际留下: %q", got)
	}
}

// TestF99SaveLLMHealthRejectsInvalidUTF8OnlyAfterCleaning 断言非法 UTF-8 也被清洗
// 而不是让整条语句被 PG 拒绝（UTF8 库在 INSERT 时即拒 → 状态丢失）。
func TestF99SaveLLMHealthRejectsInvalidUTF8OnlyAfterCleaning(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	profileID := seedLLMProfile(t, d, "zz_f99_health_utf8")
	_ = d.ClearLLMHealth(profileID)

	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	// 0xff 0xfe 是**非法** UTF-8 起始字节：PG 会以 SQLSTATE 22021 拒绝整条语句。
	h := LLMHealth{ProfileID: profileID, Fails: 1, Trips: 1,
		LastError: "truncated: \xff\xfe", LastAt: base}
	if err := d.SaveLLMHealth(h); err != nil {
		t.Fatalf("非法 UTF-8 未被清洗，状态丢失: %v", err)
	}

	var got string
	if err := d.QueryRow(`SELECT last_error FROM llm_profile_health WHERE profile_id=$1`, profileID).Scan(&got); err != nil {
		t.Fatalf("状态未落库: %v", err)
	}
	if !strings.Contains(got, "truncated:") {
		t.Fatalf("清洗把有效前缀也删掉了: %q", got)
	}
	if !strings.ContainsRune(got, '\uFFFD') {
		t.Fatalf("非法字节应被替换为 U+FFFD，实际: %q", got)
	}
}
