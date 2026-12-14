package notify

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// R108: does the dial-time guard actually fire for hosts that are NOT literal IPs?
//
// This is the only question that decides whether "hostname reaches loopback" is a
// real bypass: Dialer.Control is invoked by the resolver's dial function *after*
// resolution, so a name resolving to a blocked IP should be rejected there. We
// observe it with a real listener on 127.0.0.1 and a Control wrapper that records
// every address Control is asked about. No external traffic: the listener is local,
// and hosts that fail to resolve never leave the machine.
func TestR108DialControlCoverageForHostnames(t *testing.T) {
	t.Setenv(AllowLocalTargetsEnv, "")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()

	// Instrumented guard: same predicate as production, plus recording.
	var seen []string
	guard := func(network, address string, c syscall.RawConn) error {
		seen = append(seen, address)
		return blockInternalDial(network, address, c)
	}
	d := &net.Dialer{Timeout: 5 * time.Second, Control: guard}
	client := &http.Client{
		Timeout:   6 * time.Second,
		Transport: &http.Transport{Proxy: nil, DialContext: d.DialContext},
	}

	hosts := []string{
		"127.0.0.1",
		"localhost",
		"LOCALHOST",
		"localhost.",
		"2130706433",
		"0x7f000001",
		"017700000001",
		"127.1",
		"169.254.169.254.nip.io", // 解析尝试；本机 DNS 决定是否出网
	}
	for _, h := range hosts {
		seen = nil
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet,
			"http://"+h+":"+strconv.Itoa(port)+"/", nil)
		resp, err := client.Do(req)
		reachedLocal := err == nil
		if resp != nil {
			resp.Body.Close()
		}
		// Classify the error source.
		verdict := "BLOCKED-AT-CONTROL"
		switch {
		case reachedLocal:
			verdict = "REACHED-LOCAL-LISTENER"
		case len(seen) == 0:
			verdict = "NEVER-GOT-TO-CONTROL"
		case err != nil && (strings.Contains(err.Error(), "无法解析") ||
			strings.Contains(err.Error(), "no such host") ||
			strings.Contains(err.Error(), "cannot unmarshal")):
			verdict = "RESOLVE-FAILED"
		}
		first := ""
		if len(seen) > 0 {
			first = seen[0]
		}
		t.Logf("host=%-24s controlSaw=%-22q verdict=%s err=%v", h, first, verdict, err)
		if reachedLocal && h != "127.0.0.1" {
			t.Errorf("R108: %s 连到了本机监听端，而 Dialer.Control 未拦下（Control 看到 %q）", h, first)
		}
	}
}
