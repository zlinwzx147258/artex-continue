package server

import (
	"bytes"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// Workspace file manager — browse / view / edit / download / upload / delete the
// shared work dir (s.m.dir), where all agents write their artifacts. Every path is
// confined to the work dir root (traversal via ".." is neutralised). All routes sit
// behind requireAuth (see Handler()).

const (
	maxWorkspaceRead   = 2 << 20   // 2 MiB: files bigger than this aren't inlined for view/edit (download instead)
	maxWorkspaceWrite  = 10 << 20  // 10 MiB: cap inline JSON write body (B-20)
	maxWorkspaceUpload = 512 << 20 // 512 MiB per upload request
)

// wsRoot returns the work dir root with links resolved. The root itself may be
// reached through a symlink (or a Windows junction), and every containment check
// below is a plain string comparison — comparing a resolved path against an
// unresolved root would reject (or accept) the wrong set of paths. Falls back to
// the lexical path while the root does not exist yet: nothing resolves then, and
// nothing under it is reachable either.
func (s *Server) wsRoot() string {
	base := filepath.Clean(s.m.dir)
	if real, err := filepath.EvalSymlinks(base); err == nil {
		return filepath.Clean(real)
	}
	return base
}

// wsLexical returns the cleaned absolute path BEFORE link resolution: it is
// lexically inside the root and names whatever the caller actually typed — a link
// entry is reported as the link itself, not as its target. Deleting has to act on
// this path, otherwise "delete link" would recursively delete the directory the
// link points at instead of the link.
func (s *Server) wsLexical(rel string) (string, bool) {
	base := s.wsRoot()
	rel = strings.TrimPrefix(strings.TrimSpace(rel), "/")
	clean := filepath.Clean("/" + rel) // e.g. "/a/../../etc" → "/etc" (still rooted at "/")
	abs := filepath.Clean(filepath.Join(base, clean))
	if abs != base && !strings.HasPrefix(abs, base+string(os.PathSeparator)) {
		return "", false
	}
	return abs, true
}

// wsResolve maps a user-supplied relative path to an absolute path INSIDE the work
// dir. It returns ok=false if the path would escape the root. filepath.Clean on a
// rooted copy collapses any ".." so nothing can climb above the root lexically.
//
// Lexical confinement alone is NOT confinement: Clean + a prefix match never touch
// the filesystem, so a link that appears inside the workspace (link -> /etc, or a
// Windows junction) was followed by every downstream call — ReadFile, WriteFile,
// MkdirAll, RemoveAll, ServeFile, Create — straight out of the root, handing a
// logged-in user /etc/passwd, /proc/self/environ or jwt.key. After the lexical
// pass we therefore resolve the REAL path of the deepest existing ancestor and
// re-check containment against the real root.
func (s *Server) wsResolve(rel string) (string, bool) {
	abs, ok := s.wsLexical(rel)
	if !ok {
		return "", false
	}
	return wsRealPath(s.wsRoot(), abs)
}

// isLinkEntry reports whether an entry is a link or a Windows reparse point
// (junction / mount point). Go reports a junction as ModeIrregular, NOT ModeSymlink
// (only IO_REPARSE_TAG_SYMLINK maps to ModeSymlink), and a junction is exactly the
// unprivileged form the threat model names — `mklink /J` needs no admin rights.
func isLinkEntry(mode os.FileMode) bool {
	return mode&os.ModeSymlink != 0 || mode&os.ModeIrregular != 0
}

// wsRealPath resolves the existing prefix of abs through the filesystem and returns
// the real absolute path: the deepest resolvable ancestor plus the part that does
// not exist yet (so create-a-new-file still works). ok=false means the path cannot
// be proven to stay inside root.
//
// A component that exists but cannot be resolved — a dangling link, a link cycle —
// is refused rather than passed through: os.WriteFile/os.Create would otherwise
// CREATE the link's target outside the root, which EvalSymlinks alone cannot show.
//
// EvalSymlinks is NOT sufficient on Windows: it only follows
// IO_REPARSE_TAG_SYMLINK, while a junction (IO_REPARSE_TAG_MOUNT_POINT, creatable
// by an unprivileged `mklink /J`) is returned as-is — yet every downstream syscall
// follows it. So `jlink/secret.txt` resolved "inside" the root while ReadFile
// opened a file outside it (verified: read, write and mkdir all escaped). We
// therefore walk the path component by component with Lstat and refuse ANY reparse
// point that is not the resolved root itself; that also covers a junction or
// symlink used as an intermediate segment, which the deepest-ancestor pass misses
// when the final component does not exist yet.
//
// (a swap window between this check and the syscall still exists; closing that
// needs os.Root-style per-component opens at every call site.)
func wsRealPath(root, abs string) (string, bool) {
	// Component-wise reparse-point check on the walk from root down to abs.
	if !wsNoReparseBelow(root, abs) {
		return "", false
	}
	for p := abs; ; {
		real, err := filepath.EvalSymlinks(p)
		if err == nil {
			if suffix, rerr := filepath.Rel(p, abs); rerr == nil && suffix != "." {
				real = filepath.Join(real, suffix)
			}
			if real != root && !strings.HasPrefix(real, root+string(os.PathSeparator)) {
				return "", false
			}
			return real, true
		}
		if !os.IsNotExist(err) { // cycle, permission, I/O error: unresolvable
			return "", false
		}
		if _, lerr := os.Lstat(p); lerr == nil { // exists yet EvalSymlinks failed → dangling link
			return "", false
		}
		parent := filepath.Dir(p)
		if parent == p { // nothing on this path exists yet: keep the lexical result
			return abs, true
		}
		p = parent
	}
}

// wsNoReparseBelow reports whether every existing component strictly below root had
// no reparse point. It walks the relative segments with Lstat (which does NOT follow
// links, unlike Stat) so a junction/symlink anywhere in the path is seen for what it
// is. Components that do not exist yet terminate the walk successfully — a not-yet
// created tail cannot be a link, and its parent was already checked.
func wsNoReparseBelow(root, abs string) bool {
	rel, err := filepath.Rel(root, abs)
	if err != nil || rel == "." {
		return true
	}
	cur := root
	for _, seg := range strings.Split(rel, string(os.PathSeparator)) {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		info, lerr := os.Lstat(cur)
		if lerr != nil {
			return os.IsNotExist(lerr) // absent tail: nothing under it to follow
		}
		if info.Mode()&os.ModeSymlink != 0 || info.Mode()&os.ModeIrregular != 0 {
			return false // symlink or junction/mount point anywhere below root
		}
	}
	return true
}

// wsRel renders an absolute path back as a workspace-relative path (forward slashes).
func (s *Server) wsRel(abs string) string {
	base := s.wsRoot()
	rel, err := filepath.Rel(base, abs)
	if err != nil || rel == "." {
		return ""
	}
	return filepath.ToSlash(rel)
}

type wsEntry struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	Dir   bool   `json:"dir"`
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"` // unix millis
}

// GET /api/workspace/list?path=<rel>
func (s *Server) wsList(w http.ResponseWriter, r *http.Request) {
	abs, ok := s.wsResolve(r.URL.Query().Get("path"))
	if !ok {
		writeErr(w, 400, "非法路径")
		return
	}
	fi, err := os.Stat(abs)
	if err != nil {
		writeErr(w, 404, "路径不存在")
		return
	}
	if !fi.IsDir() {
		writeErr(w, 400, "不是目录")
		return
	}
	ents, err := os.ReadDir(abs)
	if err != nil {
		// F121 class: the raw os error (path, errno text) is not the client's business;
		// keep the wording actionable and move the detail to the server log.
		writeStoreErrMsg(w, err, "读取目录失败，请稍后重试")
		return
	}
	out := make([]wsEntry, 0, len(ents))
	for _, e := range ents {
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, wsEntry{
			Name:  e.Name(),
			Path:  s.wsRel(filepath.Join(abs, e.Name())),
			Dir:   e.IsDir(),
			Size:  info.Size(),
			MTime: info.ModTime().UnixMilli(),
		})
	}
	// 目录在前，各自按名称排序。
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	writeJSON(w, 200, map[string]any{"path": s.wsRel(abs), "entries": out})
}

// GET /api/workspace/read?path=<rel> — inline text for view/edit. Binary or oversize
// files return {binary:true}/{too_large:true} with no content (use download instead).
func (s *Server) wsRead(w http.ResponseWriter, r *http.Request) {
	abs, ok := s.wsResolve(r.URL.Query().Get("path"))
	if !ok {
		writeErr(w, 400, "非法路径")
		return
	}
	fi, err := os.Stat(abs)
	if err != nil {
		writeErr(w, 404, "文件不存在")
		return
	}
	if fi.IsDir() {
		writeErr(w, 400, "是目录，不能作为文件读取")
		return
	}
	if fi.Size() > maxWorkspaceRead {
		writeJSON(w, 200, map[string]any{"path": s.wsRel(abs), "size": fi.Size(), "too_large": true, "binary": true})
		return
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		writeStoreErrMsg(w, err, "读取文件失败，请稍后重试")
		return
	}
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		writeJSON(w, 200, map[string]any{"path": s.wsRel(abs), "size": fi.Size(), "binary": true})
		return
	}
	writeJSON(w, 200, map[string]any{"path": s.wsRel(abs), "size": fi.Size(), "binary": false, "content": string(data)})
}

// POST /api/workspace/write  {path, content} — create/overwrite a text file.
func (s *Server) wsWrite(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := decodeLimited(w, r, &req, maxWorkspaceWrite); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, http.StatusRequestEntityTooLarge, "请求体过大")
			return
		}
		writeErr(w, 400, err.Error())
		return
	}
	abs, ok := s.wsResolve(req.Path)
	if !ok || abs == s.wsRoot() {
		writeErr(w, 400, "非法路径")
		return
	}
	if f, ok := os.Lstat(abs); ok == nil && isLinkEntry(f.Mode()) {
		// Writing "through" a link writes wherever it points, so the entry itself is
		// not a valid file target: the caller must name a real path.
		writeErr(w, 400, "目标是链接，请使用其真实路径")
		return
	}
	if fi, err := os.Stat(abs); err == nil && fi.IsDir() {
		writeErr(w, 400, "目标是目录")
		return
	}
	// Re-check right before writing: the path may have been swapped for a link
	// after wsResolve proved it safe (wsResolve cannot make this atomic).
	if _, ok := wsRealPath(s.wsRoot(), abs); !ok {
		writeErr(w, 400, "非法路径")
		return
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		writeStoreErrMsg(w, err, "创建目录失败，请稍后重试")
		return
	}
	if err := os.WriteFile(abs, []byte(req.Content), 0o644); err != nil {
		writeStoreErrMsg(w, err, "写入文件失败，请稍后重试")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "path": s.wsRel(abs)})
}

// POST /api/workspace/mkdir  {path}
func (s *Server) wsMkdir(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	abs, ok := s.wsResolve(req.Path)
	if !ok || abs == s.wsRoot() {
		writeErr(w, 400, "非法路径")
		return
	}
	if f, lerr := os.Lstat(abs); lerr == nil && isLinkEntry(f.Mode()) {
		writeErr(w, 400, "目标是链接，请使用其真实路径")
		return
	}
	// MkdirAll walks the path and follows any link it meets, so re-check the real
	// path immediately before the syscall (see wsRealPath).
	if _, ok := wsRealPath(s.wsRoot(), abs); !ok {
		writeErr(w, 400, "非法路径")
		return
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		writeStoreErrMsg(w, err, "创建目录失败，请稍后重试")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "path": s.wsRel(abs)})
}

// DELETE /api/workspace/delete?path=<rel> — removes a file or a directory tree
// (confined to the work dir; the root itself can't be deleted).
func (s *Server) wsDelete(w http.ResponseWriter, r *http.Request) {
	// Lexical path, not the resolved one (see wsLexical): the entry the user named
	// decides what is deleted.
	abs, ok := s.wsLexical(r.URL.Query().Get("path"))
	if !ok {
		writeErr(w, 400, "非法路径")
		return
	}
	if abs == s.wsRoot() {
		writeErr(w, 400, "不能删除工作区根目录")
		return
	}
	// F402 (B-13): Reject any intermediate symlink/junction in parent components
	// BEFORE os.Lstat(abs). Otherwise `junction_to_outside/leaf_link` traverses
	// the intermediate link during Lstat, sees leaf_link is a link, and os.Remove
	// deletes an entry outside the workspace root.
	if _, ok := wsRealPath(s.wsRoot(), filepath.Dir(abs)); !ok {
		writeErr(w, 400, "非法路径")
		return
	}
	// Lstat, not Stat: the decision below is about the entry itself. r.URL is
	// %-decoded by net/http, so "link/.." already arrives as "." — no encoded form
	// can name the link entry itself, and RemoveAll("%2e%2e") would be a no-op anyway.
	fi, err := os.Lstat(abs)
	if err != nil {
		writeErr(w, 404, "路径不存在")
		return
	}
	if isLinkEntry(fi.Mode()) {
		// A link (or Windows junction) is deleted ITSELF. os.RemoveAll would not do
		// that: its first step is Remove, which on a directory symlink only satisfies
		// rmdir on POSIX (EISDIR on Windows) and then falls back to recursing into the
		// directory it can open — i.e. through the link — and wipes the target tree.
		// "DELETE link" where link -> the data dir would have destroyed the data.
		if err := os.Remove(abs); err != nil {
			writeStoreErrMsg(w, err, "删除失败，请稍后重试")
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	// A regular entry must still be proven inside the root: its own components are
	// already vetted, but a swap since that check could have introduced a link.
	if _, ok := wsRealPath(s.wsRoot(), abs); !ok {
		writeErr(w, 400, "非法路径")
		return
	}
	if err := os.RemoveAll(abs); err != nil {
		writeStoreErrMsg(w, err, "删除失败，请稍后重试")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// GET /api/workspace/download?path=<rel> — stream a file as an attachment.
func (s *Server) wsDownload(w http.ResponseWriter, r *http.Request) {
	abs, ok := s.wsResolve(r.URL.Query().Get("path"))
	if !ok {
		writeErr(w, 400, "非法路径")
		return
	}
	fi, err := os.Stat(abs)
	if err != nil || fi.IsDir() {
		writeErr(w, 404, "文件不存在")
		return
	}
	name := filepath.Base(abs)
	// ?inline=1 keeps the filename hint but switches the disposition to inline, so
	// the browser RENDERS the file instead of saving it. The attachment-chip
	// thumbnail needs this: an <img> subresource load ignores Content-Disposition,
	// but its "查看原图" opens the same URL as a top-level navigation, which the
	// attachment header turns into a silent download.
	//
	// Opt-in AND image-only. Serving arbitrary uploaded bytes inline on our own
	// origin would turn the workspace into a stored-XSS host (an uploaded .html
	// would run with the app's origin); the attachment default is what prevents
	// that today, so inline is granted only when the name AND the sniffed content
	// both say "image" and we pin Content-Type to that sniffed value.
	disp := "attachment"
	if r.URL.Query().Get("inline") == "1" {
		if mt, ok := inlineImageMediaType(name, abs); ok {
			disp = "inline"
			w.Header().Set("Content-Type", mt)
		}
	}
	// R55 §2.4: the inline path pinned Content-Type from a 512-byte sniff but never
	// said "nosniff". http.DetectContentType only reads the first 512 bytes, so a
	// PNG+HTML polyglot passes the image gate; without nosniff a sniffing browser is
	// free to ignore our Content-Type and render the HTML half — stored XSS on the
	// app's own origin, which is exactly what the attachment default exists to stop.
	// Set on BOTH dispositions: the header is what keeps the workspace from being a
	// content-sniffing host, and an attachment download of user-uploaded bytes has no
	// reason to be sniffed either (same treatment as finding_traffic.go:345).
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// RFC 5987 filename* keeps non-ASCII names intact; plain filename is the fallback.
	w.Header().Set("Content-Disposition", disp+"; filename=\""+sanitizeFilename(name)+"\"; filename*=UTF-8''"+url.PathEscape(name))
	http.ServeFile(w, r, abs)
}

// inlineImageMediaType reports the sniffed media type when abs is really an image
// the browser may render inline. Both gates must agree: the extension decides what
// a .html upload could otherwise masquerade as, and the sniffed header decides what
// the bytes actually are — either one alone is spoofable by the uploader.
func inlineImageMediaType(name, abs string) (string, bool) {
	ext := strings.ToLower(filepath.Ext(name))
	if ext != ".png" && ext != ".jpg" && ext != ".jpeg" && ext != ".gif" && ext != ".webp" {
		return "", false
	}
	f, err := os.Open(abs)
	if err != nil {
		return "", false
	}
	defer f.Close()
	head := make([]byte, 512)
	n, err := f.Read(head)
	if err != nil && n == 0 {
		return "", false
	}
	// DetectContentType never returns a charset for these, so the value is safe to
	// echo back verbatim as Content-Type.
	mt := http.DetectContentType(head[:n])
	switch mt {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return mt, true
	}
	return "", false
}

// POST /api/workspace/upload?path=<dir> — multipart form field "file" (one or more).
func (s *Server) wsUpload(w http.ResponseWriter, r *http.Request) {
	dirAbs, ok := s.wsResolve(r.URL.Query().Get("path"))
	if !ok {
		writeErr(w, 400, "非法路径")
		return
	}
	if fi, err := os.Stat(dirAbs); err != nil || !fi.IsDir() {
		writeErr(w, 400, "目标目录不存在")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxWorkspaceUpload)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeErr(w, 400, "解析上传失败或超出大小限制："+err.Error())
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	files := r.MultipartForm.File["file"]
	if len(files) == 0 {
		writeErr(w, 400, "缺少上传文件(表单字段 file)")
		return
	}
	saved := 0
	for _, hdr := range files {
		name := filepath.Base(hdr.Filename) // strip any path component
		if name == "" || name == "." || name == ".." {
			continue
		}
		// The upload target's real path was checked by wsResolve at :230; re-check the
		// final name too so a link named like the upload cannot receive the content.
		destAbs, okd := s.wsResolve(filepath.Join(s.wsRel(dirAbs), name))
		if !okd {
			continue
		}
		if _, okd := wsRealPath(s.wsRoot(), destAbs); !okd {
			continue
		}
		if err := saveUpload(hdr, destAbs); err != nil {
			writeStoreErrMsg(w, err, "保存上传文件失败，请稍后重试")
			return
		}
		saved++
	}
	writeJSON(w, 200, map[string]any{"uploaded": saved})
}

func saveUpload(hdr *multipart.FileHeader, dest string) error {
	src, err := hdr.Open()
	if err != nil {
		return err
	}
	defer src.Close()
	out, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, src)
	return err
}

// sanitizeFilename strips characters unsafe for a Content-Disposition filename token.
func sanitizeFilename(name string) string {
	name = strings.ReplaceAll(name, "\"", "")
	name = strings.ReplaceAll(name, "\\", "")
	name = strings.ReplaceAll(name, "\n", "")
	name = strings.ReplaceAll(name, "\r", "")
	return name
}
