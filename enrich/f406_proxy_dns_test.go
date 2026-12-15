package enrich

import (
	"net"
	"net/http"
	"testing"

	"github.com/miekg/dns"
)

func TestF406EnrichNoProxySocks5hAndDirect(t *testing.T) {
	var curProxy, curNoProxy string
	e := New(nil, func() string { return curProxy }, 1)
	defer e.Close()
	e.SetNoProxyFunc(func() string { return curNoProxy })

	tr := e.client.Transport.(*http.Transport)

	// socks5h routes external URLs and bypasses loopback + custom noProxy.
	curProxy = "socks5h://127.0.0.1:17890"
	curNoProxy = ".internal.lab"

	extReq, _ := http.NewRequest(http.MethodGet, "https://target.example.com/", nil)
	if pu, err := tr.Proxy(extReq); err != nil || pu == nil || pu.String() != "socks5h://127.0.0.1:17890" {
		t.Fatalf("external enrich proxy = (%v, %v), want socks5h://127.0.0.1:17890", pu, err)
	}
	for _, bypass := range []string{"http://127.0.0.1:8080/", "http://localhost:8080/", "https://app.internal.lab/"} {
		req, _ := http.NewRequest(http.MethodGet, bypass, nil)
		if pu, err := tr.Proxy(req); err != nil || pu != nil {
			t.Errorf("enrich %s should bypass proxy, got (%v, %v)", bypass, pu, err)
		}
	}

	// "direct" sentinel returns nil proxy.
	curProxy = "direct"
	if pu, err := tr.Proxy(extReq); err != nil || pu != nil {
		t.Fatalf("enrich direct sentinel = (%v, %v), want (nil, nil)", pu, err)
	}
}

func TestF406EnrichCustomDNSResolverFunc(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	ready := make(chan struct{})
	srv := &dns.Server{
		PacketConn:        pc,
		NotifyStartedFunc: func() { close(ready) },
		Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
			m := new(dns.Msg)
			m.SetReply(r)
			for _, q := range r.Question {
				if q.Qtype == dns.TypeA {
					m.Answer = append(m.Answer, &dns.A{
						Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
						A:   net.ParseIP("203.0.113.42"),
					})
				}
			}
			_ = w.WriteMsg(m)
		}),
	}
	go func() { _ = srv.ActivateAndServe() }()
	defer func() { _ = srv.Shutdown() }()
	<-ready

	e := New(nil, nil, 1)
	defer e.Close()
	e.SetDNSResolverFunc(func() string { return pc.LocalAddr().String() })

	r := e.activeResolver()
	if r == nil {
		t.Fatal("activeResolver returned nil")
	}
	data, err := r.QueryMultiple("f406.test.invalid")
	if err != nil || data == nil {
		t.Fatalf("QueryMultiple via custom resolver failed: data=%v err=%v", data, err)
	}
	found := false
	for _, a := range data.A {
		if a == "203.0.113.42" {
			found = true
		}
	}
	if !found {
		t.Fatalf("custom DNS resolver answer A=%v, want 203.0.113.42", data.A)
	}
}
