package config

import "testing"

var b1 = "db pool stats idle=3 inuse=1 max=32"
var b2 = "no equals here just text"

func BenchmarkWithEq(b *testing.B) {
	for i := 0; i < b.N; i++ {
		RedactText(b1)
	}
}
func BenchmarkNoEq(b *testing.B) {
	for i := 0; i < b.N; i++ {
		RedactText(b2)
	}
}
