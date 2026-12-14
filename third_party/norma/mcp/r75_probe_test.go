package mcp

import "testing"

// R75 probe — stdioCloser.Close returned nil unconditionally, dropping the
// stdin.Close error. Callers (server/mcpdiscover.go cacheDiscoveredMCPTools)
// depend on that error to notice a child that refuses to exit; with Close always
// nil the fail-closed contract never fires on the stdio transport, which is the
// only transport that really spawns a process.
func TestR75StdioClosePropagatesError(t *testing.T) {
	s := &stdioCloser{stdin: errCloser{}}
	if err := s.Close(); err == nil {
		t.Error("RED: Close() returned nil although closing stdin failed — " +
			"the caller can never see a stuck child")
		return
	}
	t.Log("GREEN: Close() propagated the stdin error")
}

// A successfully-closed stdin must still yield nil.
func TestR75StdioCloseStillNilOnSuccess(t *testing.T) {
	s := &stdioCloser{stdin: okCloser{}}
	if err := s.Close(); err != nil {
		t.Errorf("close reported %v on a clean shutdown", err)
	}
}

type errCloser struct{}

func (errCloser) Close() error { return errFake }

type okCloser struct{}

func (okCloser) Close() error { return nil }

var errFake = fakeErr("stdin already closed by the peer")

type fakeErr string

func (e fakeErr) Error() string { return string(e) }
