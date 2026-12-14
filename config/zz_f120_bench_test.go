package config

import (
	"strings"
	"testing"
)

// [F120] R66 性能缺陷的复现夹具。
//
// R66 报告：真凭据长行（含反斜杠转义）成本是每行极值，并给出可报告的最小改动
// `\s*=\s*` → `[ \t]*=[ \t]*`。F120 实测结论：
//   1. 三个 benchmark 复现了「长行是极值」的现象；
//   2. 但 R66 的替换**不改善** longCred（根因是「长度 × 模式程序规模」的线性 NFA
//      工作量，不是 `\s*` 回溯）；
//   3. 且该替换会让 `password\n=s3cret` 等 8 个跨行形态变成明文泄漏
//      （见 f120_redact_crossline_test.go）。
// 因此 F120 保留本夹具以便复核，未改动 redactKeywordPattern。
var (
	longCred = `Write {"content":"` + strings.Repeat(`\n`, 640) + ` password=x"}`
	normEq   = `db pool stats idle=3 inuse=1 max=32`
	realCred = `password=s3cret&user=bob`
)

func BenchmarkF120LongCred(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = RedactText(longCred)
	}
}

func BenchmarkF120NormEq(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = RedactText(normEq)
	}
}

func BenchmarkF120RealCred(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = RedactText(realCred)
	}
}
