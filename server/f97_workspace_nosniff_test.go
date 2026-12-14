package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// F97 · R55 §2.4 回归：`wsDownload?inline=1` 缺 `X-Content-Type-Options: nosniff`。
//
// R55 的链路：inline 只对「扩展名 ∈ {png,jpg,jpeg,gif,webp} 且前 512 字节被
// http.DetectContentType 判为图像」才放行，SVG/HTML/JS 伪装都被挡 —— 但
// DetectContentType **只看前 512 字节**，所以 PNG+HTML polyglot 能通过；该路由
// 不设 nosniff，嗅探型浏览器可以无视我们给的 Content-Type 去渲染 HTML 那半边 →
// 同 origin 存储型 XSS（正是 attachment 默认值要挡的东西）。
//
// 全仓此前只有 db/finding_traffic.go:345（证据下载）设了这个头。本组把
// /api/workspace/download 的两条 disposition 都钉住。
func TestF97WorkspaceDownloadSetsNosniff(t *testing.T) {
	root := t.TempDir()
	// 合法 PNG（8 字节签名足够让 DetectContentType 判 image/png）。
	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89")
	write := func(name string, b []byte) {
		if err := os.WriteFile(filepath.Join(root, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("ok.png", pngBytes)
	// polyglot：PNG 签名 + HTML。前 512 字节仍判为 image/png → inline 放行。
	write("polyglot.png", append(append([]byte{}, pngBytes...),
		[]byte("<html><body><script>alert(document.domain)</script></body></html>")...))
	// 伪装成 .png 的 HTML：inline 闸门必须拒绝（这条是既有行为，一并钉住）。
	write("fake.png", []byte("<html><body>x</body></html>"))
	// 普通 HTML 附件。
	write("page.html", []byte("<html><body>x</body></html>"))

	s := &Server{m: &Manager{dir: root}}

	get := func(name, query string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/api/workspace/download?path="+name+query, nil)
		rec := httptest.NewRecorder()
		s.wsDownload(rec, r)
		return rec
	}

	cases := []struct {
		name      string
		query     string
		wantDisp  string
		wantCT    string
		wantSniff bool
	}{
		{"ok.png", "", "attachment", "", true},           // 显式下载也要 nosniff
		{"ok.png", "&inline=1", "inline", "image/png", true},
		{"polyglot.png", "&inline=1", "inline", "image/png", true}, // R55 的 polyglot
		{"fake.png", "&inline=1", "attachment", "", true},          // 伪装被挡
		{"page.html", "", "attachment", "", true},
		{"page.html", "&inline=1", "attachment", "", true}, // 非图片扩展名不得 inline
	}
	for _, c := range cases {
		rec := get(c.name, c.query)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s%s: code=%d（期望 200）", c.name, c.query, rec.Code)
		}
		h := rec.Header()
		if got := h.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s%s: X-Content-Type-Options=%q，期望 nosniff", c.name, c.query, got)
		}
		if disp := h.Get("Content-Disposition"); !strings.HasPrefix(disp, c.wantDisp) {
			t.Errorf("%s%s: Content-Disposition=%q，期望以 %q 开头", c.name, c.query, disp, c.wantDisp)
		}
		if c.wantCT != "" {
			if ct := h.Get("Content-Type"); ct != c.wantCT {
				t.Errorf("%s%s: Content-Type=%q，期望 %q", c.name, c.query, ct, c.wantCT)
			}
		}
	}

	// 非法路径仍然被拒（nosniff 的加入不得改变既有拒绝语义）。`../` 被 wsResolve
	// 归一化回根内（`filepath.Clean` 后落在 root 内），因此这里是 404 而不是 400；
	// 真正越界的形态（绝对路径 / 盘符）才是 400。两种都断言，只要求「不是 200」。
	for _, bad := range []string{"../escape.txt", "C:/Windows/win.ini", "/etc/passwd"} {
		r := httptest.NewRequest(http.MethodGet, "/api/workspace/download?path="+bad, nil)
		rec := httptest.NewRecorder()
		s.wsDownload(rec, r)
		if rec.Code == http.StatusOK {
			t.Errorf("非法路径 %q 不应 200（实际 %d）", bad, rec.Code)
		}
	}
}
