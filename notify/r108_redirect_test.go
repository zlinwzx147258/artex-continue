package notify

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// R108: redirect chain behaviour, using only local httptest servers.
//
// Two questions:
//  1. same-host http->http redirect to a loopback *path* still allowed (expected);
//  2. cross-host redirect to loopback blocked by the Host comparison itself.
//
// We also check whether the CheckRedirect host comparison can be defeated by a
// host that resolves to loopback while differing textually from the origin host
// (the "different host, same IP" case) — that is what the dial-time guard must
// cover as the second line of defence.
func TestR108RedirectChainMatrix(t *testing.T) {
	t.Setenv(AllowLocalTargetsEnv, "")

	// Internal target that the redirect points at (loopback).
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("INTERNAL"))
	}))
	defer internal.Close()

	// Origin server, on loopback too so the whole test stays local.
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same-host":
			http.Redirect(w, r, internal.URL+"/", http.StatusFound)
		case "/downgrade":
			// https -> http 同主机（只比较 scheme）
			http.Redirect(w, r, "http://"+r.Host+"/x", http.StatusFound)
		case "/hop":
			http.Redirect(w, r, originURLPlaceholder, http.StatusFound)
		default:
			w.Write([]byte("ORIGIN"))
		}
	}))
	defer origin.Close()
	originURLPlaceholder = origin.URL

	got := func(rawurl string) (string, error) {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, rawurl, nil)
		resp, err := httpClient.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		b := make([]byte, 32)
		n, _ := resp.Body.Read(b)
		return string(b[:n]), nil
	}

	// ① 同主机跳转（本地 httptest 同为 127.0.0.1:<port>，Host 相同）→ 应放行
	body, err := got(origin.URL + "/same-host")
	t.Logf("① same-host(loopback->loopback) body=%-12q err=%v", body, err)

	// ② 跨主机跳转 → CheckRedirect 应拒
	body, err = got(origin.URL + "/hop") // /hop redirects to origin itself...
	t.Logf("② self-redirect body=%-12q err=%v", body, err)

	// ③ 直达内部目标（无重定向）：dial 守卫应拒
	body, err = got(internal.URL)
	t.Logf("③ direct internal body=%-12q err=%v", body, err)
	if err == nil {
		t.Errorf("R108: 直达回环 httptest 目标未被拦下（守卫失效）")
	}

	// ④ CheckRedirect 的同主机判据：用一个「同 Host 文本但不同解析」的对照，
	//    证明守卫不能只靠 Host 比较 —— 这里直接调用 CheckRedirect 观察判据。
	reqA, _ := http.NewRequest(http.MethodGet, "https://example.com/a", nil)
	reqB, _ := http.NewRequest(http.MethodGet, "http://example.com/a", nil)
	reqC, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1/a", nil)
	reqD, _ := http.NewRequest(http.MethodGet, "http://evil.com/a", nil)
	reqE, _ := http.NewRequest(http.MethodGet, "http://[::ffff:127.0.0.1]/a", nil)
	reqF, _ := http.NewRequest(http.MethodGet, "http://2130706433/a", nil)
	for _, tc := range []struct {
		name string
		req  *http.Request
	}{{"https->http 同主机", reqB}, {"https->http 跨主机", reqC},
		{"https->http 跨主机 evil", reqD}, {"https->http v4-mapped 回环", reqE},
		{"https->http inet_aton", reqF}} {
		e := httpClient.CheckRedirect(tc.req, []*http.Request{reqA})
		t.Logf("④ CheckRedirect %-26s -> %v", tc.name, e)
	}

	// ⑤ zone id：Control 收到的地址带不带 %zone，两条路都必须是「拒绝」。
	for _, addr := range []string{"[fe80::1%eth0]:80", "[fe80::1]:80", "fe80::1%eth0:80"} {
		e := blockInternalDial("tcp", addr, nil)
		t.Logf("⑤ Control(%-20s) -> %v", addr, e)
		if e == nil {
			t.Errorf("R108: Control 放行了 %s", addr)
		}
	}

	// ⑥ 真实 dial 到带 zone 的链路本地地址：无论 Go 是否保留 zone，都必须失败。
	d := &net.Dialer{Timeout: 2 * time.Second, Control: blockInternalDial}
	_, derr := d.DialContext(context.Background(), "tcp", "[fe80::1%eth0]:80")
	t.Logf("⑥ dial [fe80::1%%eth0]:80 -> %v", derr)
	if derr == nil {
		t.Errorf("R108: dial 带 zone 的链路本地地址成功了")
	}
	if derr != nil && !strings.Contains(derr.Error(), "拒绝") && !strings.Contains(derr.Error(), "无法解析") {
		t.Logf("   （错误非守卫发出，需人工判读）")
	}
}

var originURLPlaceholder string
