package server

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
)

// maxChatUpload caps a single chat-attachment upload request (memory + spill).
const maxChatUpload = 128 << 20 // 128 MiB

// B-02 caps: bound the number of attachments per chat message and the aggregate
// raw image bytes read into memory for multimodal turn delivery.
const (
	maxChatAttachments         = 20
	maxChatTurnImageTotalBytes = 20 << 20 // 20 MiB aggregate
)

// maxUploadNameBytes bounds the client-supplied filename. Most filesystems reject
// names beyond 255 bytes (Linux ENAMETOOLONG, Windows ERROR_FILENAME_EXCED_RANGE),
// and an over-long name made uniqueUploadPath spin forever probing names that can
// never be created — see maxUploadNameAttempts.
const maxUploadNameBytes = 200

// maxUploadNameAttempts bounds the "-N" de-duplication probe so a pathological
// directory can never turn uniqueUploadPath into an unbounded loop (the caller
// holds a task-delete barrier while it runs).
const maxUploadNameAttempts = 10000

// safeChatID guards the {id} path segment against traversal — task ids are numeric,
// session ids are alnum/_/- ; anything with "/" or ".." is rejected.
var safeChatID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// chatAttachment is one uploaded file as the frontend + agent see it. Path is relative
// to the chat's working dir (e.g. "uploads/report.txt"), which is the agent's CWD, so
// it can Read/Bash the file directly; Name/Size drive the UI card.
type chatAttachment struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Size int64  `json:"size"`
	// Abs 是落盘的绝对路径(m.dir 已是绝对)。建任务前暂存(scope=staging)时前端要用它把
	// 提示词写进描述;task/session 走 composeAgentMessage 在后端拼路径,不依赖此字段。
	Abs string `json:"abs,omitempty"`
}

// chatUpload implements method-1 file support: it saves one or more files into a chat's
// working dir under uploads/, so the agent opens them with its existing Read/Bash tools
// and the sent message carries their paths. No LLM-layer change here — this handler only
// puts bytes on disk. Multimodal is reached one step later, by the agent's Read tool:
// reading an image file returns it as image content (tool/files.go readImageResult), so
// an uploaded picture reaches the model only if the model calls Read on it. The manifest
// composeAgentMessage builds therefore marks image attachments as MUST-Read.
//
// POST /api/chat/upload?scope=task|session|staging&id=<id>, multipart field "file"
// (repeatable). Returns {attachments:[{name,path,size,abs}]}. Target dir mirrors the
// agent CWD layout:
//
//	scope=task    → <workDir>/tasks/<id>/uploads/
//	scope=session → <workDir>/sessions/<id>/uploads/
//	scope=staging → <workDir>/drafts/<id>/uploads/   (建任务前暂存:任务尚无 ID,
//	                文件先落这里,前端按返回的 abs 绝对路径写进任务描述)
func (s *Server) chatUpload(w http.ResponseWriter, r *http.Request) {
	var sub string
	taskScoped := false
	switch r.URL.Query().Get("scope") {
	case "task":
		sub = "tasks"
		taskScoped = true
	case "session":
		sub = "sessions"
	case "staging":
		sub = "drafts"
	default:
		writeErr(w, 400, "scope 必须是 task / session / staging")
		return
	}
	id := r.URL.Query().Get("id")
	if !safeChatID.MatchString(id) {
		writeErr(w, 400, "非法 id")
		return
	}
	if taskScoped {
		if s.m.ResolveTask(id) == nil {
			writeErr(w, 404, "task not found")
			return
		}
		if !s.engine.beginTaskOperation(id) {
			writeErr(w, http.StatusConflict, "任务正在删除，无法上传附件")
			return
		}
		defer s.engine.decInflight(id)
	}
	dir := filepath.Join(s.m.dir, sub, id, "uploads")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		writeStoreErrMsg(w, err, "建目录失败，请稍后重试")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxChatUpload)
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeErr(w, 400, "解析上传失败或超出大小限制: "+err.Error())
		return
	}
	files := r.MultipartForm.File["file"]
	if len(files) == 0 {
		writeErr(w, 400, "缺少上传文件(表单字段 file)")
		return
	}
	atts := make([]chatAttachment, 0, len(files))
	for _, hdr := range files {
		name := filepath.Base(hdr.Filename) // strip any path component
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
			continue
		}
		// Reject over-long names up front: they can never be created on disk, so
		// every Stat probe below would fail with a non-IsNotExist error forever.
		if len(name) > maxUploadNameBytes {
			writeErr(w, 400, fmt.Sprintf("文件名过长: %d 字节（上限 %d）", len(name), maxUploadNameBytes))
			return
		}
		// O_EXCL creation: probe and claim the name in ONE syscall. The old
		// Stat-then-Create pair was a TOCTOU — two concurrent uploads of the same
		// name both saw "free", both got the same dest and os.Create truncated the
		// first file into a corrupted mix of both bodies.
		f, err := claimUploadPath(dir, name)
		if err != nil {
			writeStoreErrMsg(w, err, "无法确定保存路径，请稍后重试")
			return
		}
		if err := writeClaimedUpload(hdr, f); err != nil {
			// Never leave a half-written attachment behind on a failed copy.
			_ = os.Remove(f.Name())
			writeStoreErrMsg(w, err, "保存失败，请稍后重试")
			return
		}
		base := filepath.Base(f.Name())
		atts = append(atts, chatAttachment{Name: base, Path: "uploads/" + base, Size: hdr.Size, Abs: f.Name()})
	}
	writeJSON(w, 200, map[string]any{"attachments": atts})
}

// claimUploadPath atomically claims dir/name (or dir/name-N) and returns the OPEN
// file, so no other upload can pick the same name afterwards.
//
// uniqueUploadPath's Stat-then-Create pair was a check-then-use race: two concurrent
// uploads of the same filename both observed the destination as missing, then
// os.Create truncated whichever file landed first and interleaved both bodies — the
// "never clobbers" guarantee did not actually hold. O_CREATE|O_EXCL makes the check
// and the claim one syscall; an EEXIST answer simply means "try the next candidate".
//
// Stat errors are still terminal rather than looped over (an over-long name would
// otherwise spin forever, pinning a core while the caller's task-delete barrier
// stayed up).
func claimUploadPath(dir, name string) (*os.File, error) {
	if len(name) > maxUploadNameBytes {
		return nil, fmt.Errorf("文件名过长: %d 字节（上限 %d）", len(name), maxUploadNameBytes)
	}
	f, err := claimUploadFile(dir, name)
	if err == nil {
		return f, nil
	}
	if !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; i <= maxUploadNameAttempts; i++ {
		f, err = claimUploadFile(dir, fmt.Sprintf("%s-%d%s", stem, i, ext))
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("同名文件过多，无法生成唯一文件名: %s", name)
}

// claimUploadFile is the single O_EXCL claim attempt; fs.ErrExist means "taken, try
// the next name", any other error is terminal.
func claimUploadFile(dir, name string) (*os.File, error) {
	return os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
}

// writeClaimedUpload copies the multipart body into an already-claimed file and closes
// it. Only the chat path uses it — the workspace upload keeps saveUpload, which opens
// by path plus a symlink re-check.
func writeClaimedUpload(hdr *multipart.FileHeader, dst *os.File) error {
	src, err := hdr.Open()
	if err != nil {
		dst.Close()
		return err
	}
	defer src.Close()
	_, err = io.Copy(dst, src)
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	return err
}

// uniqueUploadPath returns dir/name, or dir/name-1, dir/name-2… when it already exists,
// so re-uploading the same filename never clobbers a prior attachment.
//
// Deprecated probe-only variant: it is inherently racy (the answer can be invalidated
// before the caller creates the file) — new callers should use claimUploadPath. Kept
// because it is the reference for what claimUploadPath must produce.
//
// Errors are returned rather than looped over: the previous version only treated
// os.IsNotExist as "free" and retried forever on any other Stat error (e.g. an
// over-long name), pinning a core while the caller's task-delete barrier stayed up.
func uniqueUploadPath(dir, name string) (string, error) {
	if len(name) > maxUploadNameBytes {
		return "", fmt.Errorf("文件名过长: %d 字节（上限 %d）", len(name), maxUploadNameBytes)
	}
	dest := filepath.Join(dir, name)
	// A real error (not "missing") is terminal: retrying cannot make it go away.
	if _, err := os.Stat(dest); errors.Is(err, fs.ErrNotExist) {
		return dest, nil
	} else if err != nil {
		return "", err
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; i <= maxUploadNameAttempts; i++ {
		cand := filepath.Join(dir, fmt.Sprintf("%s-%d%s", stem, i, ext))
		if _, err := os.Stat(cand); errors.Is(err, fs.ErrNotExist) {
			return cand, nil
		} else if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("同名文件过多，无法生成唯一文件名: %s", name)
}

// composeAgentMessage appends an attachment manifest to the user's message so the agent
// knows which files were uploaded and where to Read them. baseDir is the agent's working
// dir (its CWD); we emit ABSOLUTE paths (baseDir + relative) so the agent can Read/Bash
// them unambiguously regardless of how it interprets relative paths.
//
// Image attachments are called out as pictures. F370 changed what that line means:
// the pixels now travel WITH the message (turnImages → llm.WithTurnImages → the
// adapters' buildBody), so the model sees the picture without calling Read. The
// manifest text is kept as the FALLBACK — a model the vision gate has proven blind
// gets paths and an explicit "this model cannot see pictures" notice instead — and
// the wording is therefore no longer "you must Read this", since a model that already
// received the pixels would spend a call to look at them again.
//
// The history matters here and is why this is a reword rather than a deletion: R65's
// negative control (upload manifest, no Read) put ZERO `data:image/` in the outbound
// body while the user, having seen the attachment chip, believed the picture had been
// sent. Making the call explicit fixed the silent case only when the model obeyed.
// Carrying the pixels is what makes "发图" mean "the picture was sent".
// isWithinDir reports whether target is lexically contained inside root.
// When allowEqual is false, target must be strictly below root (never root itself).
func isWithinDir(root, target string, allowEqual bool) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	if rel == "." {
		return allowEqual
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// resolveChatAttachmentPath confines a client-supplied attachment relative path
// strictly inside <baseDir>/uploads, defeating path traversal, absolute/UNC paths,
// backslashes, NUL bytes, and symlinks/junctions pointing outside uploads/ (B-02).
func resolveChatAttachmentPath(baseDir, relPath string) (string, error) {
	if baseDir == "" || relPath == "" {
		return "", fmt.Errorf("无效的附件路径")
	}
	if strings.ContainsRune(relPath, 0) || strings.ContainsRune(relPath, '\\') {
		return "", fmt.Errorf("附件路径包含非法字符")
	}
	if strings.HasPrefix(relPath, "/") || filepath.IsAbs(relPath) {
		return "", fmt.Errorf("附件路径必须为相对路径")
	}
	for _, seg := range strings.Split(relPath, "/") {
		if seg == ".." {
			return "", fmt.Errorf("附件路径不允许包含 '..'")
		}
	}
	clean := path.Clean(relPath)
	if !strings.HasPrefix(clean, "uploads/") || clean == "uploads/" {
		return "", fmt.Errorf("附件路径必须位于 uploads/ 目录下")
	}

	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", fmt.Errorf("解析附件根目录失败: %w", err)
	}
	uploadsDir := filepath.Join(absBase, "uploads")
	abs := filepath.Join(absBase, filepath.FromSlash(clean))
	if !isWithinDir(uploadsDir, abs, false) {
		return "", fmt.Errorf("附件路径超出 uploads 目录")
	}

	// Symlink/junction confinement: when uploadsDir exists, both uploadsDir itself
	// (relative to baseDir) and the target (or its deepest existing ancestor) must
	// resolve strictly inside uploadsDir.
	if _, uErr := os.Lstat(uploadsDir); uErr == nil {
		realUploads, err := filepath.EvalSymlinks(uploadsDir)
		if err != nil {
			return "", fmt.Errorf("附件目录包含无效符号链接")
		}
		if realBase, bErr := filepath.EvalSymlinks(absBase); bErr == nil {
			if !isWithinDir(realBase, realUploads, false) {
				return "", fmt.Errorf("附件 uploads 目录不能指向外部符号链接")
			}
		}
		realTarget, err := filepath.EvalSymlinks(abs)
		if err == nil {
			if !isWithinDir(realUploads, realTarget, false) {
				return "", fmt.Errorf("附件路径超出 uploads 目录")
			}
		} else if errors.Is(err, os.ErrNotExist) {
			// Reject a dangling symlink directly at abs.
			if fi, lerr := os.Lstat(abs); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("附件路径不允许无效符号链接")
			}
			// Walk up to the deepest existing ancestor under uploadsDir and ensure
			// it does not escape realUploads via an intermediate symlink/junction.
			cur := filepath.Dir(abs)
			for isWithinDir(uploadsDir, cur, true) {
				if _, aErr := os.Lstat(cur); aErr == nil {
					realAnc, sErr := filepath.EvalSymlinks(cur)
					if sErr != nil {
						return "", fmt.Errorf("附件目录包含无效符号链接")
					}
					if !isWithinDir(realUploads, realAnc, true) {
						return "", fmt.Errorf("附件路径超出 uploads 目录")
					}
					break
				} else if !errors.Is(aErr, os.ErrNotExist) {
					return "", fmt.Errorf("校验附件目录失败: %w", aErr)
				}
				parent := filepath.Dir(cur)
				if parent == cur {
					break
				}
				cur = parent
			}
		} else {
			return "", fmt.Errorf("校验附件路径失败: %w", err)
		}
	} else if !errors.Is(uErr, os.ErrNotExist) {
		return "", fmt.Errorf("校验附件目录失败: %w", uErr)
	}

	return abs, nil
}

// validateChatAttachments enforces the attachment count cap and verifies that
// every attachment path resolves strictly inside <baseDir>/uploads (B-02).
func validateChatAttachments(atts []chatAttachment, baseDir string) error {
	if len(atts) > maxChatAttachments {
		return fmt.Errorf("附件数量不能超过 %d 个", maxChatAttachments)
	}
	for _, a := range atts {
		if _, err := resolveChatAttachmentPath(baseDir, a.Path); err != nil {
			return err
		}
	}
	return nil
}

func composeAgentMessage(msg string, atts []chatAttachment, baseDir string) string {
	if len(atts) == 0 {
		return msg
	}
	if len(atts) > maxChatAttachments {
		atts = atts[:maxChatAttachments]
	}
	var lines strings.Builder
	validCount := 0
	for _, a := range atts {
		abs, err := resolveChatAttachmentPath(baseDir, a.Path)
		if err != nil {
			continue
		}
		validCount++
		switch kind, note := attachmentKind(abs); kind {
		case attImage:
			// "像素随消息送达" is stated only because it is true: the adapter attaches
			// these bytes to this very turn unless the gate has proven the model blind,
			// in which case the model gets a notice naming that fact instead. Read stays
			// available as the cross-check (and as the only path when the gate withholds).
			fmt.Fprintf(&lines, "\n- %s（%s）【图片附件：画面已随本条消息直接送达，无需调用 Read 即可看到；Read 仍可用来复核】", abs, humanBytes(a.Size))
			if note != "" {
				lines.WriteString(note)
			}
		case attUnsupportedImage:
			// F182 (R138): this used to be a bare path. The user saw a thumbnail,
			// the model saw "uploads/x.bmp" and nothing else — not even that it was
			// a picture. It is still listed as an attachment (not silently dropped)
			// and still carries Read's verdict, so the model asks for a conversion
			// instead of inventing a description or re-Reading a dead end.
			fmt.Fprintf(&lines, "\n- %s（%s）【图片附件·格式不受支持】%s", abs, humanBytes(a.Size), note)
		default:
			fmt.Fprintf(&lines, "\n- %s（%s）", abs, humanBytes(a.Size))
		}
	}
	if validCount == 0 {
		return msg
	}
	var b strings.Builder
	b.WriteString(msg)
	b.WriteString("\n\n【用户上传的附件】(绝对路径)：")
	b.WriteString(lines.String())
	b.WriteString("\n（除图片附件外，其它附件需要时用 Read/Bash 查看。）")
	return b.String()
}

// attachmentKind classifies one attachment by its CONTENT, not its name, so the
// manifest never claims a picture the Read tool would not actually return as one.
const (
	attOther = iota
	attImage
	// attUnsupportedImage is a real picture in a format the model adapters cannot
	// carry (BMP/TIFF/HEIC/AVIF/ICO). Read answers it with an explicit refusal
	// (F182), so the manifest says the same thing up front and the model never has
	// to discover it by reading a file it cannot see.
	attUnsupportedImage
)

// attachmentKind reports how Read will treat abs, plus a note when the picture
// cannot reach the model.
//
// The sniff deliberately mirrors the gate Read uses to CHOOSE the image path
// (first 512 bytes through http.DetectContentType, then the media types the
// adapters can carry). It is not a promise that Read will succeed: a truncated
// PNG sniffs as image/png here and in Read, and Read then refuses it with a
// message naming the file and the reason. That refusal is the useful signal, so
// such a file still gets the must-Read label — silence is the outcome to avoid.
//
// The size note is the one case Read cannot recover from on its own: over the
// per-image cap it refuses outright, and a model that was never warned would
// simply report failure. Telling it up front lets it ask the user to shrink the
// file instead.
func attachmentKind(abs string) (int, string) {
	f, err := os.Open(abs)
	if err != nil {
		return attOther, ""
	}
	defer f.Close()
	fi, statErr := f.Stat()
	head := make([]byte, 512)
	n, err := f.Read(head)
	if err != nil && n == 0 {
		return attOther, ""
	}
	// F182 (R138): a picture Read cannot return still has to be announced as a
	// picture. Classified from the same sniff window Read uses, through the same
	// tool package, so the manifest and the Read notice cannot drift apart.
	//
	// F185 (R145): the ICONDIR's directory must be validated against the FILE's size,
	// not against the 512-byte window this caller happens to hold — that is what made
	// a 32-entry .ico a picture to Read (whole file) and a bare path here. Read passes
	// len(data), i.e. the whole file it read; this passes fi.Size(), the whole file on
	// disk. Same quantity, so the two verdicts agree.
	fileSize := int64(0)
	if statErr == nil {
		fileSize = fi.Size()
	}
	if format := actool.UnsupportedImageFormatNameOf(head[:n], fileSize); format != "" {
		return attUnsupportedImage, actool.UnsupportedImageManifestNote(format)
	}
	if !llm.IsValidImageMediaType(llm.ImageMediaType(http.DetectContentType(head[:n]))) {
		return attOther, ""
	}
	if statErr == nil && fi.Size() > llm.MaxImageBytes {
		return attImage, fmt.Sprintf("（⚠ 该图 %s 超过单图上限 %s，Read 会拒绝；请先缩小或裁剪。）",
			humanBytes(fi.Size()), humanBytes(llm.MaxImageBytes))
	}
	return attImage, ""
}

// turnImages reads the picture attachments that can actually travel with the
// message, so the agent sees the pixels without having to choose to call Read.
//
// F370 closes R361's P0-1. Before this, the manifest was TEXT: it named each
// picture and said "必须调用 Read 打开", so whether the user's image ever reached the
// model depended on the model VOLUNTARILY calling Read. R65's negative control
// measured the result — manifest present, Read skipped, ZERO `data:image/` in the
// outbound body — while the user, having seen an attachment chip, believed the
// picture had been sent. "发图" and "已发图" disagreed, and nothing said so.
//
// This builder deliberately reuses the SAME gates attachmentKind uses, so the
// manifest, Read and the direct path cannot disagree about what a picture is:
//
//   - sniffed content type, not the extension (a text file named .png is not a
//     picture here either);
//   - unsupported containers (BMP/TIFF/HEIC/AVIF/ICO) are skipped with the format
//     note attachmentKind already produces — Read refuses them too, so carrying
//     them would only earn a 400;
//   - per-image byte cap and pixel cap, both as Read enforces them. A picture over
//     either is skipped with a note naming the limit, instead of turning the whole
//     turn into a provider error.
//
// The returned Note is what applyTurnImages puts in the model's own turn, so an
// undeliverable picture is stated rather than silently dropped.
func turnImages(atts []chatAttachment, baseDir string) []llm.TurnImage {
	if len(atts) == 0 {
		return nil
	}
	if len(atts) > maxChatAttachments {
		atts = atts[:maxChatAttachments]
	}
	out := make([]llm.TurnImage, 0, len(atts))
	var totalBytes int64
	for _, a := range atts {
		abs, err := resolveChatAttachmentPath(baseDir, a.Path)
		if err != nil {
			continue
		}
		if img, ok := readTurnImage(abs, &totalBytes); ok {
			out = append(out, img)
		}
	}
	return out
}

func readTurnImage(abs string, totalBytes *int64) (llm.TurnImage, bool) {
	f, err := os.Open(abs)
	if err != nil {
		return llm.TurnImage{}, false
	}
	defer f.Close()
	fi, statErr := f.Stat()
	if statErr == nil && fi.IsDir() {
		return llm.TurnImage{}, false
	}
	head := make([]byte, 512)
	n, err := f.Read(head)
	if err != nil && n == 0 {
		return llm.TurnImage{}, false
	}
	fileSize := int64(0)
	if statErr == nil {
		fileSize = fi.Size()
	}
	if format := actool.UnsupportedImageFormatNameOf(head[:n], fileSize); format != "" {
		// Not a format the model adapters can carry; manifest explains it.
		return llm.TurnImage{}, false
	}
	if !llm.IsValidImageMediaType(llm.ImageMediaType(http.DetectContentType(head[:n]))) {
		return llm.TurnImage{}, false
	}
	if statErr == nil && fi.Size() > llm.MaxImageBytes {
		return llm.TurnImage{
			Path: abs,
			Note: fmt.Sprintf("（⚠ 该图 %s 超过单图上限 %s，Read 会拒绝；请先缩小或裁剪。）",
				humanBytes(fi.Size()), humanBytes(llm.MaxImageBytes)),
		}, true
	}
	if *totalBytes >= maxChatTurnImageTotalBytes {
		return llm.TurnImage{
			Path: abs,
			Note: fmt.Sprintf("（⚠ 本轮图片总大小已超过上限 %s，跳过该图。）", humanBytes(maxChatTurnImageTotalBytes)),
		}, true
	}
	remainCap := int64(llm.MaxImageBytes) + 1 - int64(n)
	if remainCap < 0 {
		remainCap = 0
	}
	rest, err := io.ReadAll(io.LimitReader(f, remainCap))
	if err != nil {
		return llm.TurnImage{Path: abs, Note: "无法读取文件: " + err.Error()}, true
	}
	data := make([]byte, n+len(rest))
	copy(data, head[:n])
	copy(data[n:], rest)
	if int64(len(data)) > llm.MaxImageBytes {
		return llm.TurnImage{
			Path: abs,
			Note: fmt.Sprintf("（⚠ 该图 %s 超过单图上限 %s，Read 会拒绝；请先缩小或裁剪。）",
				humanBytes(int64(len(data))), humanBytes(llm.MaxImageBytes)),
		}, true
	}
	if *totalBytes+int64(len(data)) > maxChatTurnImageTotalBytes {
		return llm.TurnImage{
			Path: abs,
			Note: fmt.Sprintf("（⚠ 本轮图片总大小超过上限 %s，跳过该图。）", humanBytes(maxChatTurnImageTotalBytes)),
		}, true
	}
	mt := llm.ImageMediaType(http.DetectContentType(data))
	if !llm.IsValidImageMediaType(mt) {
		return llm.TurnImage{}, false
	}
	*totalBytes += int64(len(data))
	return llm.TurnImage{
		Path:      abs,
		MediaType: mt,
		Data:      base64.StdEncoding.EncodeToString(data),
		Size:      int64(len(data)),
	}, true
}

// userActivityWithAttachments builds the persisted 'user' activity. With attachments,
// Detail holds JSON {text, attachments} so the transcript renders text + attachment
// cards; Summary stays the plain text (the list payload omits Detail, lazy-loaded).
func userActivityWithAttachments(worker, text string, atts []chatAttachment) db.Activity {
	a := db.Activity{Worker: worker, Kind: "user", Summary: text}
	if len(atts) > 0 {
		blob, _ := json.Marshal(map[string]any{"text": text, "attachments": atts})
		a.Detail = string(blob)
	}
	return a
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
