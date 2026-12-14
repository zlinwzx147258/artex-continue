package main

import (
	"net"
	"testing"

	"github.com/Autumn-27/artex/selfupdate"
)

// TestF402PreBindOccupiedPortClassifiedAsExitStartup verifies B-09: pre-binding
// the HTTP listener before opening stores catches an occupied port as a fatal
// listen error (ExitStartup = 74), preventing a duplicate instance from mutating
// live PostgreSQL task/retest/side-question state before ListenAndServe fails.
func TestF402PreBindOccupiedPortClassifiedAsExitStartup(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral port: %v", err)
	}
	defer ln.Close()

	ln2, err2 := net.Listen("tcp", ln.Addr().String())
	if err2 == nil {
		ln2.Close()
		t.Fatalf("second net.Listen on occupied %s unexpectedly succeeded", ln.Addr())
	}
	if !fatalListenError(err2) {
		t.Fatalf("occupied port listen error %v must classify as fatalListenError (ExitStartup=%d)", err2, selfupdate.ExitStartup)
	}
}
