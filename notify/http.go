package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Autumn-27/norma/safedial"
	"golang.org/x/net/http/httpproxy"
)

// allowLocalTargets 决定是否允许把消息投递到环回 / 链路本地地址。
//
// 默认拒绝。这几段地址不是 IM 机器人或公网邮件服务器会出现的地方，而它们能
// 打到的东西很敏感：同机另一个服务的管理端口、以及云环境的元数据端点
// （169.254.169.254，可读出实例凭据）。投递地址是管理员配的，但一个被 XSS/CSRF
// 借用的管理会话、或共用同一 JWT 的第二个人，都能靠改配置把响应内容读回来
// ——doJSON 会把 4xx/5xx 的响应体前 200 字节写进 last_error，而投递历史接口
// 会把它回显出来，这就是一条半盲读原语。
//
// 但「本机 SMTP 中继」（127.0.0.1:25 上的 postfix）是自建邮件的常见配置，
// 一刀切会把人卡住。所以留一个显式逃生口而不是硬编码放行：
// 设置 ARTEX_NOTIFY_ALLOW_LOCAL=1 即允许。
//
// 导出为 AllowLocalTargetsEnv 是为了让测试能明确地打开它——本包与 server 包的
// 用例大量使用 127.0.0.1 上的 httptest 假接收端，不打开就全部被守卫拦下。
const AllowLocalTargetsEnv = "ARTEX_NOTIFY_ALLOW_LOCAL"

func allowLocalTargets() bool {
	v := strings.TrimSpace(os.Getenv(AllowLocalTargetsEnv))
	return v == "1" || strings.EqualFold(v, "true")
}

// isBlockedDialIP 报告目标 IP 是否属于「默认不允许投递」的地址段。
//
// 只拒绝环回、链路本地（含云元数据 169.254.169.254）、未指定与组播。
// **不拒绝** RFC1918 私网：内网自建 Mattermost / SMTP 中继是很常见的合法用法，
// 把它们一并挡掉会让功能在真实环境里直接不可用。这条取舍是刻意的——
// 防护要挡住真正敏感的目标，同时不能把正常部署一起废掉。
func isBlockedDialIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	// 逐个候选判定，命中任一即拒绝（OR 语义）。这一点很关键：先前的实现是
	// 「先把 ip 变量换成还原后的地址、再判一次」，于是任何一次还原都会**丢掉**
	// 原地址自身的判定结果——例如 ::1 会被 ::/96 规则还原成 0.0.0.1，
	// 而 0.0.0.1 既非回环也非链路本地，守卫反而从「拒绝」变成「放行」。
	// OR 语义保证新增的嵌入形态只可能让判定更严，不会削弱任何既有覆盖。
	if isBlockedAddressSegment(ip) {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		return isBlockedAddressSegment(v4)
	}
	if embedded, ok := embeddedIPv4(ip); ok {
		return isBlockedAddressSegment(embedded)
	}
	return false
}

// isBlockedAddressSegment 是「单个地址是否属于禁止投递的地址段」的判据本体。
func isBlockedAddressSegment(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast()
}

// embeddedIPv4 从 IPv6 地址里取出被嵌入的 IPv4，取不到返回 false。
//
// 判据是**前缀**而不是「末尾 4 字节长得像 IPv4」——后者会误杀
// 2001:db8:1:2:: 这类正常公网地址（R82 已用回归用例钉住）。
//
// 识别的格式：
//
//	::/96             IPv4-compatible（RFC4291 已弃用但内核仍按此处理；::7f00:1）
//	::ffff:0:0/96     IPv4-translated（RFC2765；::ffff:0:7f00:1）
//	::ffff:0:0:0/96   IPv4-translated 的写全形式（RFC2765；::ffff:0:0:127.0.0.1）
//	64:ff9b::/96      NAT64 well-known prefix（RFC6052）
//	2002::/16         6to4（RFC3056，内嵌的是中继侧的 IPv4）
//
// 前三者共用判定 v4InLow32Prefix：**前 12 字节只有零、外加至多一个 0xffff 组**，
// 此时低 32 位就是 IPv4。这个条件是安全的——全球单播是 2000::/3、ULA 是 fc00::/7、
// 链路本地是 fe80::/10，前 12 字节都不可能是「零 + 一个 ffff」，所以它只可能落在
// ::/32 这段保留空间里，不会误杀任何合法公网地址。
//
// R89：后两种 translated 形态此前不在表内。它与 R82 修的 ::7f00:1 是**同一个**
// 漏洞形状（低 32 位是 127.0.0.1，但 To4() 不认、IsLoopback/IsLinkLocal 也不认），
// 只是前缀不同——枚举式白名单每漏一种就是一次绕过，所以这里改成按上述结构性
// 条件判定，而不是继续加特例。
//
// ::ffff:a.b.c.d（v4-mapped）不在表内：它会被 To4() 提前接走，不需要在这里重复。
func embeddedIPv4(ip net.IP) (net.IP, bool) {
	ip16 := ip.To16()
	if ip16 == nil || len(ip16) != 16 || ip.To4() != nil {
		return nil, false
	}
	group := func(i int) uint16 { return uint16(ip16[2*i])<<8 | uint16(ip16[2*i+1]) }
	switch {
	case group(0) == 0x0064 && group(1) == 0xff9b && isZeroPrefix(ip16[4:12], 8):
		// 64:ff9b::/96（NAT64）。先于下面的通用条件判定：它的前 12 字节含
		// 0x0064、0xff9b 两个非零组，本就不会命中 v4InLow32Prefix。
		return net.IPv4(ip16[12], ip16[13], ip16[14], ip16[15]), true
	case group(0) == 0x2002:
		// 2002::/16（6to4）：嵌入的 IPv4 在**第 2..5 字节**，不是低 32 位。
		return net.IPv4(ip16[2], ip16[3], ip16[4], ip16[5]), true
	case v4InLow32Prefix(ip16):
		return net.IPv4(ip16[12], ip16[13], ip16[14], ip16[15]), true
	}
	return nil, false
}

// v4InLow32Prefix 报告 ip16 的前 12 字节是否只由零组成、至多再含一个 0xffff 组。
//
// 命中即意味着这是一个「低 32 位被当作 IPv4 用」的 ::/32 保留地址：
// ::/96（无 ffff）、::ffff:0:0/96（ffff 在第 8、9 字节）、
// ::ffff:0:0:0/96（ffff 在第 6、7 字节）都能被这一条覆盖，
// 将来再出现别的同族写法也会被自动纳入，不必逐个补特例。
func v4InLow32Prefix(ip16 []byte) bool {
	seenFFFF := false
	for i := 0; i < 12; i += 2 {
		hi, lo := ip16[i], ip16[i+1]
		switch {
		case hi == 0 && lo == 0:
			// 零组，允许任意多个。
		case hi == 0xff && lo == 0xff && !seenFFFF:
			seenFFFF = true
		default:
			return false
		}
	}
	return true
}

// isZeroPrefix 报告 b 的前 n 个字节是否全为 0。
func isZeroPrefix(b []byte, n int) bool {
	if len(b) < n {
		return false
	}
	for _, c := range b[:n] {
		if c != 0 {
			return false
		}
	}
	return true
}

// blockInternalDial 是 http.Transport 拨号器的 Control 钩子，在**连接建立时**
// 检查目标地址。
//
// 为什么设在拨号阶段而不是只在保存配置时校验：这里才是最终生效点。
// 它同时覆盖两种绕过配置校验的情形——DNS 重绑定（校验时解析到公网 IP、
// 真正连接时解析到内网）与重定向（虽然我们已拒绝跨主机跳转，但同主机跳转
// 仍可能把路径指到别处）。
func blockInternalDial(_, address string, _ syscall.RawConn) error {
	if safedial.IsBlockedLoopbackAddr(address) {
		return fmt.Errorf("safedial: refusing blocked loopback endpoint %s", address)
	}
	if allowLocalTargets() {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("无法解析目标地址 %q", host)
	}
	if isBlockedDialIP(ip) {
		return fmt.Errorf("拒绝投递到本机/链路本地地址 %s（如确需投递到本机服务，设置 %s=1）", ip, AllowLocalTargetsEnv)
	}
	return nil
}

var (
	proxyProviderMu  sync.RWMutex
	proxyProviderFn  func() (proxyURL, noProxy string)
	proxiedClientMu  sync.Mutex
	proxiedClientKey string
	proxiedClient    *http.Client
	proxiedTransport *http.Transport
)

// SetProxyProvider configures an optional dynamic proxy selector for outbound
// HTTP notifications. Passing nil (the default) restores strict direct-only
// delivery (notifyTransport with Proxy = nil). When configured and returning a
// non-empty proxyURL (and not "direct"), notifications are routed via
// traffic.ProxyFunc(proxyURL, noProxy) while keeping target-side SSRF checks
// (blockInternalDial semantics on target URLs + blocked loopback protection).
func SetProxyProvider(fn func() (proxyURL, noProxy string)) {
	proxyProviderMu.Lock()
	proxyProviderFn = fn
	proxyProviderMu.Unlock()
	if fn == nil {
		proxiedClientMu.Lock()
		if proxiedTransport != nil {
			proxiedTransport.CloseIdleConnections()
		}
		proxiedClientKey = ""
		proxiedClient = nil
		proxiedTransport = nil
		proxiedClientMu.Unlock()
	}
}

func canonicalHostPort(raw, defaultPort string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	h, p, err := net.SplitHostPort(s)
	if err != nil {
		if defaultPort == "" {
			return ""
		}
		h, p = s, defaultPort
	}
	h = strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(h), "]"), "[")
	if h == "" || p == "" {
		return ""
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		h = addr.WithZone("").Unmap().String()
	} else {
		h = strings.TrimSuffix(strings.ToLower(h), ".")
	}
	return net.JoinHostPort(h, p)
}

func canonicalProxyAddr(pu *url.URL) string {
	if pu == nil || pu.Host == "" {
		return ""
	}
	defPort := ""
	switch strings.ToLower(pu.Scheme) {
	case "http":
		defPort = "80"
	case "https":
		defPort = "443"
	case "socks5", "socks5h":
		defPort = "1080"
	}
	return canonicalHostPort(pu.Host, defPort)
}

func checkNotifyTargetURL(u *url.URL) error {
	if u == nil || u.Host == "" {
		return nil
	}
	if safedial.IsBlockedLoopbackAddr(u.Host) {
		return fmt.Errorf("safedial: refusing blocked loopback endpoint %s", u.Host)
	}
	if _, _, err := net.SplitHostPort(u.Host); err != nil && u.Scheme != "" {
		if safedial.IsBlockedLoopbackAddr(u.Scheme + "://" + u.Host) {
			return fmt.Errorf("safedial: refusing blocked loopback endpoint %s", u.Host)
		}
	}
	if allowLocalTargets() {
		return nil
	}
	host := u.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	host = strings.TrimSpace(host)
	if strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
		return fmt.Errorf("拒绝投递到本机/链路本地地址 %s（如确需投递到本机服务，设置 %s=1）", host, AllowLocalTargetsEnv)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		ip := net.IP(addr.WithZone("").AsSlice())
		if isBlockedDialIP(ip) {
			return fmt.Errorf("拒绝投递到本机/链路本地地址 %s（如确需投递到本机服务，设置 %s=1）", ip, AllowLocalTargetsEnv)
		}
	}
	return nil
}

func proxiedBlockInternalDial(proxyCanonical string) func(network, address string, c syscall.RawConn) error {
	return func(_, address string, _ syscall.RawConn) error {
		if safedial.IsBlockedLoopbackAddr(address) {
			return fmt.Errorf("safedial: refusing blocked loopback endpoint %s", address)
		}
		if allowLocalTargets() {
			return nil
		}
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip := net.ParseIP(host)
		if ip == nil {
			return fmt.Errorf("无法解析目标地址 %q", host)
		}
		if isBlockedDialIP(ip) {
			// Permit dialing the explicitly configured local egress proxy (e.g.
			// Mihomo mixed-port on 127.0.0.1:<port>) while keeping link-local /
			// unspecified / multicast and all non-proxy loopback targets blocked.
			if ip.IsLoopback() && !safedial.Blocked(ip, safedial.ModeSensitive) {
				addrCanon := canonicalHostPort(address, "")
				if (proxyCanonical != "" && addrCanon == proxyCanonical) || safedial.IsManagedProxyAddr(address) {
					return nil
				}
			}
			return fmt.Errorf("拒绝投递到本机/链路本地地址 %s（如确需投递到本机服务，设置 %s=1）", ip, AllowLocalTargetsEnv)
		}
		return nil
	}
}

func isDirectProxySentinel(raw string) bool {
	return strings.EqualFold(strings.TrimSpace(raw), "direct")
}

func maskNotifyProxyURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.ContainsRune(trimmed, '@') {
		return trimmed
	}
	schemeEnd := strings.Index(trimmed, "://")
	authStart := 0
	if schemeEnd >= 0 {
		authStart = schemeEnd + 3
	}
	authEnd := len(trimmed)
	for i := authStart; i < len(trimmed); i++ {
		switch trimmed[i] {
		case '/', '?', '#':
			authEnd = i
			goto done
		}
	}
done:
	auth := trimmed[authStart:authEnd]
	lastAt := strings.LastIndexByte(auth, '@')
	if lastAt < 0 {
		return trimmed
	}
	return trimmed[:authStart] + "***@" + auth[lastAt+1:] + trimmed[authEnd:]
}

func validateNotifyProxyURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	masked := maskNotifyProxyURL(trimmed)
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("解析代理地址 %q 失败", masked)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	case "":
		return nil, fmt.Errorf("代理 %q 缺少协议(用 http://、https://、socks5:// 或 socks5h://)", masked)
	default:
		return nil, fmt.Errorf("不支持的代理协议 %q(用 http、https、socks5 或 socks5h)", u.Scheme)
	}
	if u.Host == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("代理 %q 缺少主机地址", masked)
	}
	return u, nil
}

func normalizeNotifyNoProxy(extra string) string {
	base := []string{"127.0.0.1", "localhost", "::1"}
	out := make([]string, 0, len(base)+4)
	seen := make(map[string]struct{}, len(base)+4)
	add := func(tok string) {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			return
		}
		k := strings.ToLower(tok)
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		out = append(out, tok)
	}
	for _, b := range base {
		add(b)
	}
	for _, f := range strings.FieldsFunc(extra, func(r rune) bool {
		switch r {
		case ',', ';', '\r', '\n', ' ', '\t':
			return true
		}
		return false
	}) {
		add(f)
	}
	return strings.Join(out, ",")
}

func buildNotifyProxyFunc(pu *url.URL, normNoProxy string) func(*http.Request) (*url.URL, error) {
	proxyStr := pu.String()
	cfg := &httpproxy.Config{
		HTTPProxy:  proxyStr,
		HTTPSProxy: proxyStr,
		NoProxy:    normNoProxy,
	}
	fn := cfg.ProxyFunc()
	return func(req *http.Request) (*url.URL, error) {
		if req == nil || req.URL == nil {
			return pu, nil
		}
		target := req.URL
		scheme := strings.ToLower(target.Scheme)
		host := target.Host
		if host == "" {
			host = req.Host
		}
		if (scheme != "http" && scheme != "https") || host != target.Host {
			cp := *target
			if scheme == "wss" {
				cp.Scheme = "https"
			} else if scheme != "https" {
				cp.Scheme = "http"
			}
			cp.Host = host
			target = &cp
		}
		return fn(target)
	}
}

func notifyClientForRequest() (*http.Client, error) {
	proxyProviderMu.RLock()
	fn := proxyProviderFn
	proxyProviderMu.RUnlock()
	if fn == nil {
		return httpClient, nil
	}
	proxyURL, noProxy := fn()
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" || isDirectProxySentinel(proxyURL) {
		return httpClient, nil
	}
	pu, err := validateNotifyProxyURL(proxyURL)
	if err != nil {
		return nil, err
	}
	normNoProxy := normalizeNotifyNoProxy(noProxy)
	key := pu.String() + "\x00" + normNoProxy

	proxiedClientMu.Lock()
	defer proxiedClientMu.Unlock()
	if proxiedClient != nil && proxiedClientKey == key {
		return proxiedClient, nil
	}
	pfn := buildNotifyProxyFunc(pu, normNoProxy)
	clone := buildNotifyTransport()
	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
		Control: proxiedBlockInternalDial(canonicalProxyAddr(pu)),
	}
	clone.DialContext = dialer.DialContext
	clone.Proxy = func(r *http.Request) (*url.URL, error) {
		if r != nil && r.URL != nil {
			if err := checkNotifyTargetURL(r.URL); err != nil {
				return nil, err
			}
		}
		return pfn(r)
	}
	if proxiedTransport != nil {
		proxiedTransport.CloseIdleConnections()
	}
	proxiedTransport = clone
	proxiedClientKey = key
	proxiedClient = &http.Client{
		Timeout:       httpClient.Timeout,
		Transport:     clone,
		CheckRedirect: httpClient.CheckRedirect,
	}
	return proxiedClient, nil
}

// notifyDialer 是投递专用的拨号器：超时 + 上面那个守卫。
var notifyDialer = &net.Dialer{Timeout: 10 * time.Second, Control: blockInternalDial}

// notifyTransport 在默认 Transport 的基础上只加一个拨号守卫。
// 用 Clone 保留默认的全部调优（连接池、HTTP/2、超时等），避免为了加一个检查
// 而改动其它行为。
//
// **Proxy 必须显式置空**（审计 53）：Clone 会把 DefaultTransport 的
// `Proxy: ProxyFromEnvironment` 一并复制，于是部署环境一旦设了
// HTTP_PROXY/HTTPS_PROXY，每一次投递都会先拨号到代理，而 Control 钩子看到的
// 是**代理**的地址——环回、链路本地（含云元数据 169.254.169.254）、未指定地址
// 这些真正要挡的目标从不经过 blockInternalDial，守卫等于不存在（Go 的
// httpproxy 只跳过 localhost，不跳过链路本地与未指定地址）。反向的坑同样存在：
// 代理自己跑在 127.0.0.1 时，不设逃生口连代理都被拒、功能直接不可用。
//
// 通知投递的目标是管理员配置的固定 endpoint，「守卫必然生效」优先于「隐式跟随
// 环境代理」。本包刻意不提供隐式代理继承：要经代理请显式配置（配置入口应把
// 代理写进渠道配置或进程配置，而不是靠环境变量悄悄改变投递路径）。
var notifyTransport = buildNotifyTransport()

// buildNotifyTransport 单独成函数，便于回归用例覆盖「DefaultTransport 被换成
// 非 *http.Transport」的兜底分支（见 b5_proxy_test.go）。
func buildNotifyTransport() *http.Transport {
	t, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		// 默认 Transport 被人替换成别的实现时，Clone 拿不到任何调优参数，
		// 但**守卫不能因此消失**——否则 SSRF 防护静默失效，比丢一点调优严重得多。
		return &http.Transport{Proxy: nil, DialContext: notifyDialer.DialContext}
	}
	clone := t.Clone()
	clone.Proxy = nil // 见上：保留环境代理会让 Control 只校验代理地址
	clone.DialContext = notifyDialer.DialContext
	return clone
}

// httpClient 是所有渠道投递共用的客户端。
//
// 刻意**不**复用项目的全局出口代理（server 侧的 GlobalProxy）：那个代理是给渗透
// 目标流量用的，常是不稳定的隧道，而通知的可用性不该被目标网络的抖动绑架。
// IM 推送直连即可。超时设为 15 秒——比这更慢的对端实际上已经是故障状态。
//
// 拒绝跨主机重定向：本功能的投递地址都是「一个固定 endpoint」形态，正常不会
// 重定向到别的主机；而这几家的凭据（钉钉的 access_token、企微的 key、Telegram 的
// bot token）**就在 URL 里**，跟随跨主机跳转等于把凭据交给重定向目标。同主机
// 的跳转（如末尾补斜杠）仍允许。
//
// 同主机但 **HTTPS→HTTP 降级**也要拒（R82）：三条渠道的真实 endpoint 都带
// host 而不带端口（open.feishu.cn / oapi.dingtalk.com / qyapi.weixin.qq.com），
// 所以 https 与 http 的 Host **完全相同** —— 只比 Host 的话，对端（或中间人）
// 回一个 `Location: http://同主机/...` 就能让带凭据的地址以明文再发一次，
// 与「拒绝跨主机跳转」要防的「凭据交给非预期接收方」是同一类风险，区别只在
// 收方是同一台主机上的明文链路。降级本身没有任何合法用途：配置里的地址是
// https，跳成 http 只可能是被要求降级。
var httpClient = &http.Client{
	Timeout:   15 * time.Second,
	Transport: notifyTransport,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("重定向次数过多")
		}
		if len(via) > 0 {
			if req.URL.Host != via[0].URL.Host {
				return fmt.Errorf("拒绝跨主机重定向（%s → %s）", via[0].URL.Host, req.URL.Host)
			}
			if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
				return fmt.Errorf("拒绝 HTTPS 降级重定向（%s → %s）：凭据会以明文发出",
					via[0].URL.Scheme, req.URL.Scheme)
			}
		}
		return nil
	},
}

// respBodyLimit 限制读取响应体的大小。对端异常时可能吐回超大内容，而我们只需要
// 错误码和一小段错误描述用于展示在投递历史里。
const respBodyLimit = 8 << 10

// doJSON 发送一次请求并返回响应体（已限长）。
//
// payload 为 nil 时发送空 body（用于 GET 或平台不要求 body 的场景）。
// headers 里的键值原样附加，用于通用 Webhook 的自定义头。
//
// 错误分类是这个函数的核心职责：网络层失败与 5xx/408/429 归为「可重试」，
// 其余 4xx 归为「永久失败」——重试一个 403 只是把同一个错误刷 3 遍日志。
func doJSON(ctx context.Context, method, url string, headers map[string]string, payload any) ([]byte, error) {
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			// 序列化失败是本地 bug（配置字段类型不对），重试也不会变好。
			return nil, Permanent(fmt.Errorf("构造请求体失败: %w", err))
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		// URL 非法——多半是用户把地址填错了，属于永久失败。
		// 这里同样不能透传 err：url.Parse 的错误文本里含完整地址。
		return nil, Permanent(fmt.Errorf("请求地址非法: %s", redactRequestTarget(url)))
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	cl, err := notifyClientForRequest()
	if err != nil {
		return nil, fmt.Errorf("通知代理配置无效: %v", err)
	}
	resp, err := cl.Do(req)
	if err != nil {
		// 连接被拒、DNS 失败、超时——多为瞬时故障，交给退避重试。
		//
		// 错误文本必须脱敏后再往外传。原因：http.Client.Do 返回的是 *url.Error，
		// 它的 Error() 是 `Op "完整URL": 底层错误`，而本功能这几家的凭据**就在 URL 里**
		// （钉钉 access_token、企微 key、飞书 hook id、Telegram /bot<token>/）。
		// 不脱敏的话，凭据会顺着这条错误串流到四个地方：notification_deliveries
		// 的 last_error（明文落库）、投递历史接口的响应（**绕过渠道配置的掩码**）、
		// 服务端日志、以及测试发送接口回给前端的 502 文本。
		return nil, fmt.Errorf("请求失败: %s", redactTransportError(err))
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, respBodyLimit))
	if readErr != nil {
		return nil, fmt.Errorf("读取响应失败: %w", readErr)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return raw, nil
	}
	// 429（限流）与 408（超时）值得重试；其余 4xx 是配置或权限问题，重试无意义。
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout {
		return nil, fmt.Errorf("对方限流或超时 (HTTP %d): %s", resp.StatusCode, snippet(raw))
	}
	if resp.StatusCode >= 500 {
		return nil, fmt.Errorf("对方服务异常 (HTTP %d): %s", resp.StatusCode, snippet(raw))
	}
	return nil, Permanent(fmt.Errorf("对方拒绝请求 (HTTP %d): %s", resp.StatusCode, snippet(raw)))
}

// snippet 把响应体压成一行短文本，用于错误信息。响应里可能带换行与大量空白，
// 直接塞进 last_error 会让投递历史页面排版崩掉。
//
// 同时做一次地址脱敏（F61）：last_error 会明文落库并由投递历史接口回显给浏览器
// ——这条路径**绕过渠道配置的掩码**。对端（或冒充对端的中间层）在错误响应里
// 回显请求地址是很常见的（`{"error":"invalid hook: https://...?key=xxx"}`），
// 而本功能这几家的凭据就在地址里，于是凭据顺着 last_error 重新泄露出来。
// 与 redactTransportError 同一个理由，只是一个作用于 URL 字段、一个作用于文本。
func snippet(raw []byte) string {
	return redactURLsInText(OneLine(string(raw), 200))
}

// redactRequestTarget 把投递地址压成「scheme://host/…」，用于错误信息。
//
// 这是本包唯一的地址脱敏口径，刻意做得**足够粗暴**：除了 scheme 与 host，
// 其余一律丢弃。原因是没有一个「通用且安全」的方式判断 URL 的哪一段是凭据：
//
//	钉钉   凭据在 query      /robot/send?access_token=xxx
//	企微   凭据在 query      /cgi-bin/webhook/send?key=xxx
//	飞书   凭据在**路径末段** /open-apis/bot/v2/hook/<hook_id>
//	Telegram 凭据在**路径中段** /bot<token>/sendMessage
//
// 想「只保留有用部分」就得按渠道打补丁，而漏掉任何一家就是一次凭据泄露。
// 保留 host 已经够用于排查（DNS 解析不了、连不上、证书不对都能定位），
// 具体是哪个机器人由渠道配置里的掩码尾号提示去认。
//
// 解析失败时返回固定占位符——绝不把原始串回显出去。
func redactRequestTarget(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "(地址不可解析)"
	}
	return u.Scheme + "://" + u.Host + "/…"
}

// redactTransportError 从传输层错误里剥掉地址，只保留底层原因。
//
// *url.Error 的结构是 {Op, URL, Err}，Error() 会把 URL 一起打出来。
// 这里显式取 Err 字段，绕开它的 Error() ——比事后做字符串替换更可靠，
// 因为替换要正确应对 URL 编码/转义后的各种变体，容易漏。
func redactTransportError(err error) string {
	var uerr *url.Error
	if errors.As(err, &uerr) {
		host := ""
		if u, parseErr := url.Parse(uerr.URL); parseErr == nil {
			host = u.Host
		}
		if uerr.Err != nil {
			return fmt.Sprintf("%s %s: %s", uerr.Op, host, uerr.Err)
		}
		return fmt.Sprintf("%s %s: 未知错误", uerr.Op, host)
	}
	// 非 *url.Error（如重定向策略返回的错误）也可能带地址，统一走脱敏。
	return redactURLsInText(err.Error())
}

// redactURLsInText 把一段文本里出现的 http(s) 地址替换成脱敏形态。
//
// 用于兜底那些拿不到结构化字段的错误（重定向策略错误、第三方库的自定义错误）。
// 只识别 http/https 前缀，按空白与引号切分——地址不会包含这两类字符。
func redactURLsInText(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		rest := s[i:]
		if strings.HasPrefix(rest, "http://") || strings.HasPrefix(rest, "https://") ||
			strings.HasPrefix(rest, "socks5://") || strings.HasPrefix(rest, "socks5h://") {
			end := len(rest)
			if j := strings.IndexAny(rest, " \t\n\"'"); j >= 0 {
				end = j
			}
			b.WriteString(redactRequestTarget(rest[:end]))
			i += end
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}
