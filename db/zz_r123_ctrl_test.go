package db

import (
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"golang.org/x/net/idna"
)

// R123 controls for the accept-criterion harness, applied to forms whose
// reachability is ALREADY established by F165 (fullwidth digits, U+3002 dots).
// If the harness cannot reproduce those known-reachable rows, its "unreachable"
// verdicts for other rows cannot be trusted either -- that is exactly the class
// of instrument error R89 warns about.
func TestR123AcceptHarnessControls(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	accepted := make(chan string, 64)
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			accepted <- "hit"
			c.Close()
		}
	}()

	probe := func(label, host string) {
		for len(accepted) > 0 {
			<-accepted
		}
		tr := &http.Transport{Proxy: nil}
		cl := &http.Client{Transport: tr, Timeout: 4 * time.Second}
		resp, gerr := cl.Get(fmt.Sprintf("http://%s:%d/", host, port))
		es := ""
		if gerr != nil {
			es = gerr.Error()
			if len(es) > 90 {
				es = es[:90]
			}
		}
		if resp != nil {
			resp.Body.Close()
		}
		time.Sleep(150 * time.Millisecond)
		got := "no-accept"
		select {
		case <-accepted:
			got = "ACCEPT"
		default:
		}
		// what the client-side mapping produced
		mapped := ""
		if a, e := idna.Lookup.ToASCII(host); e == nil {
			mapped = a
		} else {
			mapped = "ERR:" + e.Error()
		}
		t.Logf("%-30s host=%-24q idna=%-28q accept=%-9s err=%q", label, host, mapped, got, es)
	}

	// positive controls: F165 measured these as reaching loopback
	probe("CTRL fullwidth digits", "\uff11\uff12\uff17.\uff10.\uff10.\uff11")
	probe("CTRL U+3002 dots", "127\u30020\u30020\u30021")
	probe("CTRL U+FF0E dots", "127\uff0e0\uff0e0\uff0e1")
	probe("CTRL plain localhost", "localhost")
	probe("CTRL plain 127.0.0.1", "127.0.0.1")
	// the row in question: fullwidth digits + ZWJ
	probe("QUESTION fullwidth+ZWJ", "\uff11\uff12\uff17\u200d.\uff10.\uff10.\uff11")
	probe("QUESTION fullwidth+ZWJ 2", "\uff11\uff12\uff17.\uff10.\uff10.\uff11\u200d")
	probe("QUESTION ZWJ only", "local\u200dhost")
}
// TestR123RepeatStability repeats each probe to rule out a flaky accept verdict.
func TestR123RepeatStability(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	accepted := make(chan string, 64)
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			accepted <- "hit"
			c.Close()
		}
	}()
	for _, host := range []string{
		"\uff11\uff12\uff17\u200d.0.0.1",
		"\uff11\uff12\uff17\u200d.\uff10.\uff10.\uff11",
		"local\u200dhost",
		"local\u200chost",
		"local\u00a0host",
	} {
		hits := 0
		for i := 0; i < 3; i++ {
			for len(accepted) > 0 {
				<-accepted
			}
			tr := &http.Transport{Proxy: nil}
			cl := &http.Client{Transport: tr, Timeout: 4 * time.Second}
			resp, _ := cl.Get(fmt.Sprintf("http://%s:%d/", host, port))
			if resp != nil {
				resp.Body.Close()
			}
			time.Sleep(200 * time.Millisecond)
			select {
			case <-accepted:
				hits++
			default:
			}
		}
		t.Logf("STABILITY host=%-26q accepts=%d/3", host, hits)
	}
}
