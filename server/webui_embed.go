//go:build embedui

package server

import (
	"embed"
	"io/fs"
	"log"
	"net/http"
	"path"
	"strings"
)

// webuiDist holds the statically-exported frontend (built with
// `cd web && npm run build:static`, then copied into server/webui/dist). Compiled
// into the binary only when building with `-tags embedui`. The `all:` prefix is
// required so Next's `_next/` asset dir (leading underscore) is included.
//
// NOTE: server/webui/dist is gitignored and therefore absent in a clean clone, so
// `go build -tags embedui` fails there with "pattern all:webui/dist: no matching
// files found". Run ./build.sh first (it builds the frontend and syncs it); the
// default `go build ./...` is unaffected because webui_stub.go is used instead.
//
//go:embed all:webui/dist
var webuiDist embed.FS

// webuiHandler serves the embedded SPA. Public (no JWT) — auth is enforced
// client-side and on /api. Serves the exported per-route index.html files and
// falls back to index.html so client-side routing still resolves unknown paths.
func (s *Server) webuiHandler() http.Handler {
	root, err := fs.Sub(webuiDist, "webui/dist")
	if err != nil {
		panic(err)
	}
	// fix: 空目录会让 go:embed 编译失败（"contains no embeddable files"），但
	// 「有文件、却没有 index.html」的半成品/陈旧导出能顺利编过。那种二进制每个
	// 路由都命中最后的 SPA 兜底并返回一个 404，用户只看到白屏，日志里没有任何
	// 线索。这里在启动阶段直接给出可执行的原因，而不是让它变成一次无声的 404。
	if _, err := fs.Stat(root, "index.html"); err != nil {
		log.Printf("前端已内嵌（-tags embedui），但 server/webui/dist 缺少 index.html：页面会返回 404。请重新执行 `cd web && npm run build:static`，再同步 web/out 到 server/webui/dist 后重新编译。")
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if p == "" {
			p = "index.html"
		}
		// 1) exact file (assets: _next/*, favicon.ico, ...)
		// 2) route dir → <p>/index.html (trailingSlash export)
		// 3) <p>.html
		// 4) SPA 兜底 → index.html（交给客户端路由）
		for _, cand := range []string{p, p + "/index.html", p + ".html"} {
			if serveFileIfExists(w, r, root, cand) {
				return
			}
		}
		http.ServeFileFS(w, r, root, "index.html")
	})
}

// serveFileIfExists serves name from fsys when it exists as a regular file.
func serveFileIfExists(w http.ResponseWriter, r *http.Request, fsys fs.FS, name string) bool {
	f, err := fsys.Open(name)
	if err != nil {
		return false
	}
	st, statErr := f.Stat()
	_ = f.Close()
	if statErr != nil || st.IsDir() {
		return false
	}
	http.ServeFileFS(w, r, fsys, name)
	return true
}
