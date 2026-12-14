package agent

import "os"

// readCompactionSource reads agent/compaction.go for source-level guards.
//
// R393 · several F391/R392 properties are wiring-level ("does this function read the
// stats it was given", "is this predicate gated on the right counter") and are not
// reachable from a unit test without a live PostgreSQL ExplorationStore — the agent
// package has none (every DB test SKIPs with NO DATABASE CONFIGURED). A source guard
// is the honest trade: it cannot prove behaviour, but it catches the exact one-line
// edit that would silently break the wiring, which is the failure mode observed.
//
// ⚠️ Known limitation: os.ReadFile reads the file ON DISK, so `go test -overlay`
// mutations are invisible to these guards (verified in R392/R393). They defend against
// a real commit, not against an overlay experiment.
func readCompactionSource() (string, error) {
	b, err := os.ReadFile("compaction.go")
	if err != nil {
		return "", err
	}
	return string(b), nil
}
