package config

import "testing"

// [F109] Cost-distribution reproduction for the three buckets F102 measured on
// 3,005 real production `=` lines. Kept in-repo so the numbers can be re-taken.
var (
	bEqColon = `level=info ts=2026-11-14T20:00:00Z msg=handled GET /api/tasks 200 12ms`
	bEqJSON  = `{"level":"info","msg":"handled","path":"/api/tasks","status":200,"duration_ms":12}`
	bEqOnly  = `db pool stats idle=3 inuse=1 max=32`
	bColon   = `Authorization: Bearer sk-abcdefghijklmnopqrstuvwxyz`
)

func BenchmarkEqColon(b *testing.B) {
	for i := 0; i < b.N; i++ {
		RedactText(bEqColon)
	}
}

func BenchmarkEqJSON(b *testing.B) {
	for i := 0; i < b.N; i++ {
		RedactText(bEqJSON)
	}
}

func BenchmarkEqOnly(b *testing.B) {
	for i := 0; i < b.N; i++ {
		RedactText(bEqOnly)
	}
}

func BenchmarkColon(b *testing.B) {
	for i := 0; i < b.N; i++ {
		RedactText(bColon)
	}
}

// Sub-benchmarks isolate the two regex passes so the per-path win is visible.
func BenchmarkHeaderPassOnly(b *testing.B) {
	for i := 0; i < b.N; i++ {
		redactHeaderText(bEqColon)
	}
}

func BenchmarkJSONPassOnly(b *testing.B) {
	for i := 0; i < b.N; i++ {
		redactJSONKVText(bEqJSON)
	}
}

func BenchmarkHeaderPassJSONLine(b *testing.B) {
	for i := 0; i < b.N; i++ {
		redactHeaderText(bEqJSON)
	}
}
