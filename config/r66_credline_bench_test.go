package config

import (
	"testing"
)

// r66CredLine is the ONE line out of 3,000 real production server_logs lines for
// which F101's keyword pre-screen returns true. Reported by
// TestR66ShowCredLines; pasted verbatim (single line, real text).
const r66CredLine = `[activity] task 14 丢弃活动记录(该任务累计第 46 条) worker=work#12 kind=tool_use tool=Write tuid=call_00_p5gi1m2zp7vcmzf6t0ftzl5c reason=pg_error(55P03) summary="Write {\"content\": \"$ErrorActionPreference = 'Continue'\\nWrite-Output \\\"=== curl.…": ERROR: canceling statement due to lock timeout (SQLSTATE 55P03)`

func BenchmarkR66CredLineEndToEnd(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = RedactText(r66CredLine)
	}
}

func BenchmarkR66CredLinePreF109(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = redactTextPreF109(r66CredLine)
	}
}

func BenchmarkR66CredLineKeywordRegexOnly(b *testing.B) {
	b.ReportAllocs()
	var sink string
	for i := 0; i < b.N; i++ {
		sink = redactKeywordRe.ReplaceAllString(r66CredLine, "x")
	}
	_ = sink
}

func BenchmarkR66CredLineKeywordUngated(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = redactKeywordReplaceAllUngated(r66CredLine)
	}
}

func BenchmarkR66CredLineHeaderOnly(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = redactHeaderText(r66CredLine)
	}
}

func BenchmarkR66CredLineJSONKVOnly(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = redactJSONKVText(r66CredLine)
	}
}

func BenchmarkR66CredLinePrescreen(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = redactKeywordMayMatch(r66CredLine)
	}
}

// Length scaling: is the cost linear in line length or super-linear (backtracking)?
func BenchmarkR66CredLinePrefixes(b *testing.B) {
	for _, n := range []int{64, 128, 200, 265, 330} {
		if n > len(r66CredLine) {
			continue
		}
		s := r66CredLine[:n]
		b.Run(string(rune('0'+n/100))+string(rune('0'+(n/10)%10))+string(rune('0'+n%10)), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = RedactText(s)
			}
		})
	}
}
