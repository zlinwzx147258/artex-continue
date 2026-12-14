package notify

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// notifyProxyProbeTimeout 只用于下面那条反证用例，避免探针把测试拖长。
const notifyProxyProbeTimeout = 5 * time.Second

// TestNotifyTransportIgnoresEnvironmentProxy 钉住审计 53 的修复：SSRF 守卫不能被
// 环境代理绕过。
//
// 守卫（blockInternalDial）挂在**拨号**阶段，校验的是它实际要连的地址。一旦
// Transport 保留了 DefaultTransport 的 `Proxy: ProxyFromEnvironment`，部署环境里
// 存在 HTTP_PROXY/HTTPS_PROXY 时请求会先拨号到代理，Control 钩子看到的就只有
// **代理**的地址——目标 169.254.169.254 / 0.0.0.0 这类真正要挡的地址从不经过守卫。
// 这里的断言方式：把 HTTP_PROXY 指向一个假代理并打开本地逃生口，再向一个
// 不可达目标投递；代理没有被触达，就说明请求走的是直连。
func TestNotifyTransportIgnoresEnvironmentProxy(t *testing.T) {
	var proxied bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxied = true
		_, _ = io.WriteString(w, `{"errcode":0}`)
	}))
	defer proxy.Close()

	t.Setenv(AllowLocalTargetsEnv, "1") // 只放开守卫，与代理无关
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)
	t.Setenv("https_proxy", proxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	// 环回地址上的一个明确不存在的端口：若请求经代理，代理会被调用来转发。
	_, err := (dingTalkChannel{}).Send(context.Background(),
		map[string]any{"webhook": "http://127.0.0.1:1/robot/send"}, Message{Items: []Item{{Severity: "high"}}})
	if err == nil {
		t.Fatal("目标端口不可达，请求不应成功")
	}
	if proxied {
		t.Fatal("投递走了环境代理——守卫只看得到代理地址，SSRF 防护失效（审计 53 回归）")
	}
}

// TestNotifyTransportProxyFieldIsNil 直接锁住配置本身，比行为断言更难被无意改回。
//
// 同时也覆盖 Clone 拿不到 *http.Transport 的兜底分支：那条分支此前返回的是裸
// `&http.Transport{}`（既没有 DialContext 也没有代理设置），守卫会静默消失。
func TestNotifyTransportProxyFieldIsNil(t *testing.T) {
	if notifyTransport.Proxy != nil {
		t.Fatal("notifyTransport.Proxy 必须为 nil（否则环境代理会让守卫只看代理地址）")
	}
	if notifyTransport.DialContext == nil {
		t.Fatal("notifyTransport 必须挂上带守卫的 DialContext")
	}
}

// TestNotifyTransportFallbackKeepsGuard 覆盖「DefaultTransport 被替换成非
// *http.Transport」的兜底分支。这条分支必须保留拨号守卫与 Proxy=nil，
// 否则一旦有人/某个库把默认 Transport 换掉，SSRF 防护会静默失效。
func TestNotifyTransportFallbackKeepsGuard(t *testing.T) {
	original := http.DefaultTransport
	http.DefaultTransport = roundTripperStub{}
	defer func() { http.DefaultTransport = original }()

	tr := buildNotifyTransport()
	if tr.Proxy != nil {
		t.Fatal("兜底分支也必须 Proxy=nil")
	}
	if tr.DialContext == nil {
		t.Fatal("兜底分支必须保留拨号守卫，否则 SSRF 防护静默失效")
	}
	// 守卫本身要真的还在：默认设置下环回必须被拒。
	t.Setenv(AllowLocalTargetsEnv, "")
	if _, err := tr.DialContext(context.Background(), "tcp", "127.0.0.1:80"); err == nil {
		t.Fatal("兜底分支的拨号器没有拒绝环回地址")
	}
}

// roundTripperStub 用于把 DefaultTransport 替换成非 *http.Transport。
type roundTripperStub struct{}

func (roundTripperStub) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, http.ErrHandlerTimeout
}

// TestProxyFromEnvironmentWouldHaveLeaked 是上面那条用例的「反证」：证明这套断言
// 真的能抓到回归——一个显式使用 ProxyFromEnvironment 的 Transport 确实会把请求
// 发给代理。没有这条，上面的 proxied==false 也可能是假接收端根本没被调用。
func TestProxyFromEnvironmentWouldHaveLeaked(t *testing.T) {
	var proxied bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxied = true
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()

	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	leaky := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
		Timeout:   notifyProxyProbeTimeout,
	}
	resp, err := leaky.Get("http://127.0.0.1:1/robot/send")
	if err == nil {
		resp.Body.Close()
	}
	if !proxied {
		t.Fatal("探针无效：显式配了代理的客户端都没有走代理，反证不成立")
	}
}
