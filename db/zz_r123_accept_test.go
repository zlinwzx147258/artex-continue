package db

import (
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"
)

// R123 reachability criterion: a LOCAL LISTENER ACCEPT, per R89's own correction.
//
// R89 established on this host that "a dial connected" is NOT a reliable signal
// (TUN / fake-ip proxy accepts even non-existent addresses). The criterion R89
// settled on instead is: does a real local listener actually accept the
// connection? That cannot be forged by the proxy. This test uses exactly that,
// binds only 127.0.0.1/::1 (nothing external), and sends no request to any real
// external target.
//
// Proxy must be explicitly nil: this environment sets HTTP_PROXY, and with it on
// the client would dial the proxy instead of the target -- measuring the wrong
// thing. ARTEX itself does the same (agent/provider.go and notify set
// `transport.Proxy = nil`).
func TestR123ListenerAcceptCriterion(t *testing.T) {
	ln4, err4 := net.Listen("tcp4", "127.0.0.1:0")
	if err4 != nil {
		t.Fatalf("listen v4: %v", err4)
	}
	defer ln4.Close()
	ln6, err6 := net.Listen("tcp6", "[::1]:0")
	if err6 != nil {
		t.Logf("listen v6 unavailable: %v", err6)
	}
	if ln6 != nil {
		defer ln6.Close()
	}
	port := ln4.Addr().(*net.TCPAddr).Port

	// acceptRec records any accepted connection for the duration of the test.
	type hit struct{ from string }
	accepted := make(chan hit, 16)
	accept := func(l net.Listener, tag string) {
		for {
			c, aerr := l.Accept()
			if aerr != nil {
				return
			}
			accepted <- hit{tag}
			c.Close()
		}
	}
	go accept(ln4, "v4")
	if ln6 != nil {
		go accept(ln6, "v6")
	}

	forms := []struct{ name, host string }{
		{"ZWJ U+200D", "local\u200dhost"},
		{"ZWNJ U+200C", "local\u200chost"},
		{"ZWSP U+200B (F165 fixed)", "local\u200bhost"},
		{"plain localhost (control)", "localhost"},
		{"NBSP U+00A0 (control)", "local\u00a0host"},
		{"U+3000 (control)", "local\u3000host"},
		{"U+202E (control)", "local\u202ehost"},
	}
	for _, f := range forms {
		// drain
		for len(accepted) > 0 {
			<-accepted
		}
		url := fmt.Sprintf("http://%s:%d/r123", f.host, port)
		tr := &http.Transport{Proxy: nil}
		cl := &http.Client{Transport: tr, Timeout: 4 * time.Second}
		resp, gerr := cl.Get(url)
		es := ""
		if gerr != nil {
			es = gerr.Error()
			if len(es) > 80 {
				es = es[:80]
			}
		}
		if resp != nil {
			resp.Body.Close()
		}
		time.Sleep(150 * time.Millisecond)
		got := "no-accept"
		select {
		case h := <-accepted:
			got = "ACCEPT(" + h.from + ")"
		default:
		}
		var allowed bool
		r123Gate(&allowed, AssetGateInput{Domain: f.host})
		verdict := ""
		switch {
		case got != "no-accept" && allowed:
			verdict = "** LIVE GAP **"
		case got != "no-accept" && !allowed:
			verdict = "client-reaches, gate blocks"
		case got == "no-accept":
			verdict = "unreachable here"
		}
		t.Logf("%-28s host=%q gate.allowed=%-5v client=%s err=%q -> %s",
			f.name, f.host, allowed, got, es, verdict)
	}
}
