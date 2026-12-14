package db

import (
	"errors"
	"fmt"
	"testing"
)

// F108 · 补测 db/logs.go 的 clampLogLimit。
//
// F103 §3.3：clampLogLimit 在全部 _test.go 里零符号引用。而它修的是一条真实的
// 用户可见故障：HTTP 层（server.getLogsHistory）只夹了【上界】，于是
// `?limit=-1` 原样传给 PostgreSQL，整个请求以 "LIMIT must not be negative"
// 失败 —— 本该返回一个空页，却变成 500。
//
// 这里既钉住纯函数边界，也钉住【真 PG 行为】：负 limit 必须能执行成功。
func TestF108ClampLogLimitBoundaries(t *testing.T) {
	cases := []struct {
		in, want int
		why      string
	}{
		{-1, 0, "负数必须夹成 0（PostgreSQL 的 LIMIT 不接受负数）"},
		{-1000, 0, "任意负数同理"},
		{0, 0, "0 是合法值（空页），保持不动"},
		{1, 1, "正数保持不动"},
		{500, 500, "较大正数保持不动"},
		{1 << 30, 1 << 30, "只夹下界，不夹上界（上界由 HTTP 层负责）"},
	}
	for _, c := range cases {
		if got := clampLogLimit(c.in); got != c.want {
			t.Errorf("clampLogLimit(%d) = %d, want %d —— %s", c.in, got, c.want, c.why)
		}
	}
}

// TestF108ClampLogLimitNegativeLimitExecutesOnPostgres 是【真 PG 执行】断言：
// 负 limit 经过 RecentLogs 后必须能跑通，而不是让 PostgreSQL 报
// "LIMIT must not be negative"（SQLSTATE 2201W）。
//
// 同时用一个前置自检证明本测试有判别力：直接把 -1 拼进 LIMIT 必须失败。
func TestF108ClampLogLimitNegativeLimitExecutesOnPostgres(t *testing.T) {
	d, _, _ := testSetup(t)
	t.Cleanup(func() { d.Close() })

	// 前置自检：不加夹取时 PostgreSQL 确实拒绝负数 LIMIT。
	var n int
	err := d.QueryRow(`SELECT 1 FROM server_logs LIMIT -1`).Scan(&n)
	if err == nil {
		t.Fatal("前置自检失败：PostgreSQL 竟然接受了 LIMIT -1，本测试无判别力")
	}
	t.Logf("前置自检：裸 LIMIT -1 被 PostgreSQL 拒绝（%v）", err)

	// 经 clampLogLimit 的路径必须成功，且返回空页（不是错误）。
	logs, err := d.RecentLogs(-1)
	if err != nil {
		t.Fatalf("RecentLogs(-1) 必须成功返回空页，实得错误: %v（即 clampLogLimit 失效）", err)
	}
	if len(logs) != 0 {
		t.Fatalf("RecentLogs(-1) 返回 %d 行，want 0（LIMIT 0）", len(logs))
	}
	// 正数路径仍要能返回数据（修复不能把正常路径一并夹死）。
	if _, err := d.RecentLogs(1); err != nil {
		t.Fatalf("RecentLogs(1) 失败: %v", err)
	}
}

// TestF108InsertLogCleansNULAndKeepsRow 顺带钉住最近日志链路上的另一条契约
// （InsertLog 的 utf8Clean），因为它和 clampLogLimit 同属 server_logs 这条
// 用户可见路径，而 F103 的缺口清单里 logsDropped 也是这几个函数之一。
func TestF108InsertLogCleansNULAndKeepsRow(t *testing.T) {
	d, _, _ := testSetup(t)
	t.Cleanup(func() { d.Close() })

	id, err := d.InsertLog("warn", "f108", "before\x00after")
	if err != nil {
		t.Fatalf("InsertLog 含 NUL 的文本必须仍能落库（清洗而不是拒绝）: %v", err)
	}
	if id == 0 {
		t.Fatal("InsertLog 返回 id=0")
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM server_logs WHERE id=$1`, id) })

	var text string
	if err := d.QueryRow(`SELECT text FROM server_logs WHERE id=$1`, id).Scan(&text); err != nil {
		t.Fatal(err)
	}
	if text != "beforeafter" {
		t.Fatalf("落库文本 = %q, want %q（NUL 应被删除、其余内容保留）", text, "beforeafter")
	}
}

// TestF108IsPostgresDeadlockOnlyMatches40P01 钉住重试判据本身（与上面的
// WithDeadlockRetry 测试互补）：只有 40P01 才算死锁，且必须能穿透包装。
func TestF108IsPostgresDeadlockOnlyMatches40P01(t *testing.T) {
	// 真对象：40P01 → true（含被 fmt.Errorf("%w") 包装的情形）
	if !isPostgresDeadlock(f51Deadlock()) {
		t.Fatal("40P01 必须被判为死锁")
	}
	if !isPostgresDeadlock(fmt.Errorf("apply schema: %w", f51Deadlock())) {
		t.Fatal("被包装的 40P01 必须仍被判为死锁（errors.As 路径）")
	}
	// 非 40P01 的 SQLSTATE → false
	if isPostgresDeadlock(f108SerializationFailure()) {
		t.Fatal("40001 不得被判为死锁（retry.go 注释明确不重试该类）")
	}
	// 普通错误 → false
	if isPostgresDeadlock(errors.New("permission denied")) {
		t.Fatal("非 SQLSTATE 错误不得被判为死锁")
	}
	// nil → false
	if isPostgresDeadlock(nil) {
		t.Fatal("nil 不得被判为死锁")
	}
}
