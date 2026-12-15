package selfupdate

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Repo 是发布源。写死而不是做成配置项：更新源可配等于给任何能改配置的人一条
// 远程代码执行通道，对一个渗透测试平台来说这个口子开不得。
const Repo = "zlinwzx147258/artex-continue"

// latestURL 是 GitHub 的"最新正式版"接口。它会自动跳过 prerelease 和 draft。
const latestURL = "https://api.github.com/repos/" + Repo + "/releases/latest"

// allowedHosts 限定升级链路能访问的域名。配合下面的 checkRedirect，
// 任何一跳被重定向到名单外的主机都会直接失败——这是防止 DNS 污染 / 中间人
// 把二进制换掉的第一道闸门，第二道是 SHA256SUMS 比对。
var allowedHosts = map[string]bool{
	"api.github.com":                       true,
	"github.com":                           true,
	"objects.githubusercontent.com":        true, // release 资产实际落地的对象存储
	"release-assets.githubusercontent.com": true,
	"raw.githubusercontent.com":            true,
}

// Release 是 GitHub Release 里我们关心的字段。
type Release struct {
	TagName     string    `json:"tag_name"`
	Name        string    `json:"name"`
	Body        string    `json:"body"`
	Draft       bool      `json:"draft"`
	Prerelease  bool      `json:"prerelease"`
	PublishedAt time.Time `json:"published_at"`
	HTMLURL     string    `json:"html_url"`
	Assets      []Asset   `json:"assets"`
}

// Asset 是 Release 上挂的一个文件。
type Asset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
	Size int64  `json:"size"`
}

// NewClient 构造一个只认 GitHub 域名的 HTTP 客户端。proxy 为空则直连。
//
// 刻意不复用默认 Transport：升级链路必须强制走 TLS 且校验证书，不能被别处
// 设置的 InsecureSkipVerify 之类影响到。
//
// perf: server/update.go calls this once per update check, so every call owned a
// private connection pool with no idle reaping (IdleConnTimeout 0 = never evicts)
// — a peer that holds connections open leaked one socket/FD per poll, forever. A
// header timeout is also required: without it a peer that accepts the socket but
// never answers is only bounded by the download-sized 30-minute Client.Timeout.
func NewClient(proxy string) *http.Client {
	tr := &http.Transport{
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second, // check calls must fail fast, not wait out Client.Timeout
		IdleConnTimeout:       90 * time.Second, // reap pooled conns; the client is short-lived
	}
	if p := strings.TrimSpace(proxy); p != "" {
		// audit: the parse error was swallowed, so a very common way of writing a
		// proxy — "127.0.0.1:8080" without a scheme — made url.Parse fail and the
		// transport silently fell back to a DIRECT connection. The upgrade then
		// bypassed the operator's proxy (the only route out on an isolated
		// network) and failed with a confusing network error. Assume http:// when
		// no scheme is present.
		if !strings.Contains(p, "://") {
			p = "http://" + p
		}
		pu, err := url.Parse(p)
		if err != nil {
			log.Printf("[update] 代理地址 %q 无法解析，将不使用代理：%v", proxy, err)
		} else {
			tr.Proxy = http.ProxyURL(pu)
		}
	}
	return &http.Client{
		Transport: tr,
		Timeout:   30 * time.Minute, // 下载整包，不能按请求级超时卡死
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("重定向次数过多")
			}
			return checkURL(req.URL)
		},
	}
}

// Get performs a whitelisted GET with this package's client, applying checkURL to
// the FIRST request as well.
//
// audit: the host allow-list only ran from CheckRedirect, which net/http never
// calls for the initial request. Any caller passing a URL from outside this
// package therefore reached a non-GitHub host with no check at all — the current
// call sites do call checkURL by hand, but the Client itself did not enforce what
// its comment claims. This helper makes the enforcement part of the client's own
// API so a new call site cannot miss it.
func Get(ctx context.Context, c *http.Client, rawURL string) (*http.Response, error) {
	return doGet(ctx, c, rawURL, nil)
}

// doGet is Get with extra request headers (the GitHub API needs an Accept that
// the asset downloads do not).
func doGet(ctx context.Context, c *http.Client, rawURL string, extra map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	if err := checkURL(req.URL); err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "artex-selfupdate")
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	return c.Do(req)
}

// CloseIdleConnections tells the client's transport to drop pooled idle
// connections. Paired with the IdleConnTimeout above it lets callers that own a
// short-lived client (server/update.go) release its pool deterministically
// instead of waiting for the reaper.
func CloseIdleConnections(c *http.Client) {
	if c == nil {
		return
	}
	if tr, ok := c.Transport.(interface{ CloseIdleConnections() }); ok {
		tr.CloseIdleConnections()
	}
}

// checkURL 强制 https + 域名白名单。
func checkURL(u *url.URL) error {
	if u.Scheme != "https" {
		return fmt.Errorf("拒绝非 HTTPS 地址: %s", u.Scheme+"://"+u.Host)
	}
	if !allowedHosts[strings.ToLower(u.Hostname())] {
		return fmt.Errorf("拒绝非 GitHub 域名: %s", u.Hostname())
	}
	return nil
}

// FetchLatest 查询最新正式版。
func FetchLatest(ctx context.Context, c *http.Client) (*Release, error) {
	resp, err := doGet(ctx, c, latestURL, map[string]string{"Accept": "application/vnd.github+json"})
	if err != nil {
		return nil, fmt.Errorf("访问 GitHub 失败（可在「系统 → 网络代理」中配置 Mihomo 或代理）: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusForbidden, resp.StatusCode == http.StatusTooManyRequests:
		// 未认证的 GitHub API 是每 IP 每小时 60 次，共用出口 IP 时很容易撞上。
		return nil, fmt.Errorf("GitHub 接口限流（每小时 60 次），请稍后再试")
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("仓库 %s 尚未发布任何正式版本", Repo)
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("GitHub 返回 %d", resp.StatusCode)
	}

	var rel Release
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, fmt.Errorf("解析 Release 失败: %w", err)
	}
	if strings.TrimSpace(rel.TagName) == "" {
		return nil, fmt.Errorf("Release 缺少 tag")
	}
	return &rel, nil
}

// AssetName 返回当前平台对应的发布包名，与 build.sh 的 package_binary 保持一致：
// artex-<版本>-<os>-<arch>.zip（版本号不带 v 前缀）。
func AssetName(tag, goos, goarch string) string {
	return fmt.Sprintf("artex-%s-%s-%s.zip", strings.TrimPrefix(tag, "v"), goos, goarch)
}

// FindAsset 在 Release 里按名字找资产。
func (r *Release) FindAsset(name string) (Asset, bool) {
	for _, a := range r.Assets {
		if strings.EqualFold(a.Name, name) {
			return a, true
		}
	}
	return Asset{}, false
}
