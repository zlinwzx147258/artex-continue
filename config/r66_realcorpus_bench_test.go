// R66: does F109's pre-screen slow down the REAL-CREDENTIAL path?
// Runs three implementations over the SAME real production log corpus (read-only
// dump from the artex DB, passed in as a file) and reports ns/op per line, so
// the "5938 ns vs promised 25 ns" question is answered on real data instead of
// on the benchmark's 5 hand-written lines.
package config

import (
	"bufio"
	"os"
	"strings"
	"testing"
)

func loadLines(b *testing.B, path string) []string {
	b.Helper()
	f, err := os.Open(path)
	if err != nil {
		b.Skipf("no corpus at %s: %v", path, err)
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 1<<20)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r\n")
		if line != "" {
			out = append(out, line)
		}
	}
	if len(out) == 0 {
		b.Skip("empty corpus")
	}
	return out
}

// Bucket the corpus so the measurement separates "lines that really carry a
// credential" from "lines that merely contain = or :", which is the distinction
// the 5938 ns figure blurs.
func bucket(lines []string) (withEq, realCred, benign []string) {
	for _, l := range lines {
		if !strings.Contains(l, "=") {
			benign = append(benign, l)
			continue
		}
		withEq = append(withEq, l)
		if redactKeywordMayMatch(l) {
			realCred = append(realCred, l)
		} else {
			benign = append(benign, l)
		}
	}
	return
}

func corpusPath() string {
	if p := os.Getenv("R66_LOG_CORPUS"); p != "" {
		return p
	}
	return "r66_prodlogs.txt"
}

// BenchmarkR66RealCorpusAll runs the CURRENT (gated) path over every real line.
func BenchmarkR66RealCorpusAll(b *testing.B) {
	lines := loadLines(b, corpusPath())
	b.ReportAllocs()
	b.ResetTimer()
	n := 0
	for i := 0; i < b.N; i++ {
		_ = RedactText(lines[i%len(lines)])
		n++
	}
	_ = n
}

// BenchmarkR66RealCorpusPreF109 runs the PRE-F109 (ungated header/JSON) path
// over the same corpus — the "before" side of the regression question.
func BenchmarkR66RealCorpusPreF109(b *testing.B) {
	lines := loadLines(b, corpusPath())
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = redactTextPreF109(lines[i%len(lines)])
	}
}

// BenchmarkR66RealCredentialOnly isolates the subset of real lines where the
// keyword pre-screen returns TRUE, i.e. the lines that pay the pre-screen AND
// the regex. This is the path the "~25 ns" comment does NOT cover.
func BenchmarkR66RealCredentialOnly(b *testing.B) {
	lines := loadLines(b, corpusPath())
	_, realCred, _ := bucket(lines)
	if len(realCred) == 0 {
		b.Skip("no real-credential lines in corpus")
	}
	b.Logf("real-credential lines: %d / %d", len(realCred), len(lines))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = RedactText(realCred[i%len(realCred)])
	}
}

// BenchmarkR66BenignEqualsOnly isolates the target case the 25 ns promise was
// written for: lines that contain '=' but no credential pattern.
func BenchmarkR66BenignEqualsOnly(b *testing.B) {
	lines := loadLines(b, corpusPath())
	withEq, _, _ := bucket(lines)
	benign := make([]string, 0, len(withEq))
	for _, l := range withEq {
		if !redactKeywordMayMatch(l) {
			benign = append(benign, l)
		}
	}
	if len(benign) == 0 {
		b.Skip("no benign '=' lines in corpus")
	}
	b.Logf("benign '=' lines: %d / %d", len(benign), len(lines))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = RedactText(benign[i%len(benign)])
	}
}

// BenchmarkR66PrescreenOnly measures just the predicate on the real corpus.
func BenchmarkR66PrescreenOnly(b *testing.B) {
	lines := loadLines(b, corpusPath())
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = redactKeywordMayMatch(lines[i%len(lines)])
	}
}

// loadCorpus is loadLines for *testing.T (same parsing, no *testing.B).
func loadCorpus(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Skipf("no corpus at %s: %v", path, err)
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 1<<20)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r\n")
		if line != "" {
			out = append(out, line)
		}
	}
	if len(out) == 0 {
		t.Skip("empty corpus")
	}
	return out
}
