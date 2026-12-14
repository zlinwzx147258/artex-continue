// R66 second pass: the same question on 7,206 REAL production log lines that are
// longer than 200 bytes — the population where the F109 regex cost actually
// shows up (the 3,000-line sample had almost none).
package config

import (
	"testing"
)

// BenchmarkR66LongAll: current gated path over every long real line.
func BenchmarkR66LongAll(b *testing.B) {
	lines := loadLines(b, corpusPath())
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = RedactText(lines[i%len(lines)])
	}
}

// BenchmarkR66LongPreF109: the pre-F109 path over the same lines.
func BenchmarkR66LongPreF109(b *testing.B) {
	lines := loadLines(b, corpusPath())
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = redactTextPreF109(lines[i%len(lines)])
	}
}

// BenchmarkR66LongKeywordOnly isolates F101's regex on the long lines.
func BenchmarkR66LongKeywordOnly(b *testing.B) {
	lines := loadLines(b, corpusPath())
	b.ReportAllocs()
	var sink string
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sink = redactKeywordRe.ReplaceAllString(lines[i%len(lines)], "x")
	}
	_ = sink
}
