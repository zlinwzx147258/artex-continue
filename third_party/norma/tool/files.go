package tool

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"  // registers the GIF decoder for the header-only geometry probe
	_ "image/jpeg" // likewise for JPEG
	_ "image/png"  // likewise for PNG
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/Autumn-27/norma/llm"
)

// NewRead builds the Read tool: reads a file with cat -n style line numbers and
// optional offset/limit.
func NewRead() CoreTool {
	return Build(Spec{
		Name:        "Read",
		Description: "Reads a file from the local filesystem and returns its contents with line numbers. Use offset/limit for large files. Always read a file before editing it. Image files (PNG/JPEG/GIF/WebP) are returned as an image you can see directly — read them instead of asking for a description. Other picture formats (BMP/TIFF/HEIC/AVIF/ICO) cannot be shown; Read says so explicitly and asks for a PNG/JPEG conversion.",
		Prompt:      "file_path may be absolute or relative to the working directory. Output lines are prefixed with their 1-based line number. Image files are returned as image content (offset/limit do not apply).",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"file_path": map[string]any{"type": "string", "description": "Path to the file to read."},
				"offset":    map[string]any{"type": "integer", "description": "1-based line to start from."},
				"limit":     map[string]any{"type": "integer", "description": "Max lines to read (default 2000)."},
			},
			"required": []any{"file_path"},
		},
		ReadOnly:    always,
		Concurrent:  always,
		Permissions: allowReadOnly,
		Run:         runRead,
	})
}

const maxLineLen = 2000

// needSniff is the longest prefix sniffImageMediaType can need: http.DetectContentType
// reads at most 512 bytes, so an image is identifiable (and therefore refusable before
// the read) from this window alone.
const needSniff = 512

func runRead(_ context.Context, input json.RawMessage, tc *ToolContext) (Result, error) {
	var in struct {
		FilePath string `json:"file_path"`
		Offset   int    `json:"offset"`
		Limit    int    `json:"limit"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return Result{}, err
	}
	path := resolvePath(tc, in.FilePath)
	info, err := os.Stat(path)
	if err != nil {
		return Errorf(fmt.Sprintf("Error reading %s: %v", in.FilePath, err)), nil
	}
	if info.IsDir() {
		return Errorf(fmt.Sprintf("Error: %s is a directory, not a file. Use LS or Glob to list its contents.", in.FilePath)), nil
	}
	// 放大守卫(R78): 图片的单图上限(5 MiB)以前只在 readImageResult 里生效, 而那是
	// os.ReadFile 把整个文件读进堆【之后】—— 上限之外的部分早已分配。上传通道的上限是
	// 128 MiB, 所以这条路径的真实峰值由上传决定而不是 5 MiB。超限的大图一定是
	// 非法的, 所以这里提前用文件大小拒绝, 结果与读完后拒绝【逐字节相同】, 只是不再
	// 把几十 MiB 读进来。先嗅探文件头(仅 512B)确认它确实是图片, 再按大小拒绝, 这样
	// 普通的大文本文件不会被误拒。
	//
	// F185 (R145): the guard used to recognise only the formats http.DetectContentType
	// names, so a 128 MiB BMP — the very case that motivated the upload cap — still
	// allocated 128 MiB and was then answered with one sentence. The unsupported
	// picture formats are recognised from the same window now, and the refusal below is
	// word-for-word the one the whole-file path would have produced (UnsupportedImageNotice
	// with the same size), so recognising them earlier changes the allocation, not the
	// answer.
	if info.Size() > llm.MaxImageBytes {
		if data, err := readHead(path); err == nil {
			if format := UnsupportedImageFormatNameOf(data, info.Size()); format != "" {
				return Text(UnsupportedImageNotice(in.FilePath, info.Size(), format)), nil
			}
			if sniffImageMediaType(data) != "" {
				return oversizedImageResult(in.FilePath, int(info.Size())), nil
			}
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Errorf(fmt.Sprintf("Error reading %s: %v", in.FilePath, err)), nil
	}
	// Images are probed BEFORE the binary check: every PNG/JPEG contains NUL
	// bytes, so isBinary would swallow them into the opaque "[binary file ...]"
	// notice and the model would never see the picture. sniffImageMediaType is
	// the only gate here, so non-image binaries still fall through to isBinary
	// below and keep their exact previous behaviour.
	if mediaType := sniffImageMediaType(data); mediaType != "" {
		return readImageResult(in.FilePath, mediaType, data)
	}
	// F182 (R138): a picture in a format the adapters cannot carry must not fall
	// into the opaque binary notice below — that left the model unable to tell an
	// image it cannot see from an arbitrary blob, so it guessed. Sits after the
	// supported-image check (so PNG/JPEG/GIF/WebP keep their image block) and
	// before isBinary (which would otherwise swallow every one of them, since all
	// five formats carry NUL bytes). Exact magic-number matching, so real binaries
	// keep the previous notice byte-for-byte.
	if format := UnsupportedImageFormatName(data); format != "" {
		return Text(UnsupportedImageNotice(in.FilePath, int64(len(data)), format)), nil
	}
	if isBinary(data) {
		return Text(fmt.Sprintf("[binary file %s not shown — %d bytes]", in.FilePath, len(data))), nil
	}
	lines := strings.Split(string(data), "\n")
	start := 0
	if in.Offset > 0 {
		start = in.Offset - 1
	}
	if start > len(lines) {
		start = len(lines)
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 2000
	}
	end := start + limit
	if end > len(lines) {
		end = len(lines)
	}
	var b strings.Builder
	for i := start; i < end; i++ {
		line := lines[i]
		if len(line) > maxLineLen {
			line = line[:runeFloor(line, maxLineLen)] + "… [line truncated]"
		}
		fmt.Fprintf(&b, "%6d\t%s\n", i+1, line)
	}
	if b.Len() == 0 {
		if len(data) == 0 {
			return Text("(file is empty)"), nil
		}
		return Text("(no lines in the requested range)"), nil
	}
	return Text(readCapture(tc, b.String(), start)), nil
}

// readOutputBonus lifts the Read tool's output budget above the shared default
// (ToolContext.MaxOutputChars): Read gets a little more room before truncating.
const readOutputBonus = 1000

// readCapture bounds Read's line-numbered output. When it exceeds the Read budget
// (MaxToolOutputChars + readOutputBonus) it cuts at a line boundary and tells the
// model the exact offset to continue from — the source file is already on disk, so
// there is no need to spill a copy: the model just pages on with Read(offset=…).
// start is the 0-based line the output began at.
func readCapture(tc *ToolContext, s string, start int) string {
	max := maxOut(tc) + readOutputBonus
	if len(s) <= max {
		return s
	}
	head, headLines := headWithinBudget(s, max)
	nextOffset := start + headLines + 1 // 1-based file line to continue from
	return head + fmt.Sprintf(
		"\n... [Read truncated to fit the output limit. Continue reading the file with Read offset=%d (and an optional limit), or narrow with Grep/`sed -n`.] ...",
		nextOffset)
}

// headWithinBudget returns the largest whole-line prefix of s within max bytes and
// the number of lines it contains. Falls back to a hard cut if a single line
// already exceeds the budget (no newline within reach).
func headWithinBudget(s string, max int) (string, int) {
	if len(s) <= max {
		return s, strings.Count(s, "\n")
	}
	cut := strings.LastIndexByte(s[:max], '\n')
	if cut < 0 {
		return s[:runeFloor(s, max)], 0
	}
	head := s[:cut+1]
	return head, strings.Count(head, "\n")
}

// readHead returns the leading sniff window of path (needSniff bytes at most, well
// under the whole file). It exists so an oversized image can be identified from its
// magic number and refused *without* allocating the payload — reading this window is
// the only I/O the refusal costs.
func readHead(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, needSniff)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, err
	}
	return buf[:n], nil
}

// sniffImageMediaType reports the media type of data when it is an image the
// llm adapters can carry, or "" when it is not (or is only a truncated header
// DetectContentType cannot place, which correctly falls back to isBinary).
//
// http.DetectContentType reads at most the first 512 bytes and recognises
// PNG/JPEG/GIF/WebP natively, so no hand-rolled magic-number table is needed;
// the explicit switch keeps the accepted set in lockstep with llm's.
func sniffImageMediaType(data []byte) llm.ImageMediaType {
	mt := llm.ImageMediaType(http.DetectContentType(data))
	if llm.IsValidImageMediaType(mt) {
		return mt
	}
	return ""
}

// readImageResult returns an image file as a structured tool result: a short
// one-line caption plus the raw bytes as an llm image block, so the model sees
// the picture instead of a "[binary file ... not shown]" placeholder.
//
// offset/limit are deliberately ignored: they address lines, and an encoded
// image has no meaningful line structure. The whole file is returned (or a
// clear error if it is over the cap) — silently returning a slice of an image
// would hand the model corrupt pixels it cannot detect.
//
// The size check (R78) stays HERE even though runRead refuses an oversized image
// before reading it: the file can grow between that stat and this call, so this is
// the authoritative check and the pre-read gate is only an allocation guard. Both
// report through oversizedImageResult, so the two cannot drift apart.
func readImageResult(filePath string, mediaType llm.ImageMediaType, data []byte) (Result, error) {
	if len(data) > llm.MaxImageBytes {
		return oversizedImageResult(filePath, len(data)), nil
	}
	// Validate BEFORE handing the bytes to a provider. http.DetectContentType only
	// reads the first 512 bytes, so a file whose header is intact but whose body
	// was cut short (an interrupted download, a half-written screenshot, a
	// fixture) still probes as image/png. Base64 preserves bytes exactly, so the
	// provider — not us — is where that surfaces: Anthropic checks image integrity
	// and returns an opaque 400 that names neither the file nor the reason, on a
	// turn the operator has no way to attribute. A clear local refusal is strictly
	// better: it names the file, says why, and costs the model nothing.
	if reason := imageIntegrityError(mediaType, data); reason != "" {
		return Errorf(fmt.Sprintf(
			"[image %s not shown — %s. The file looks like %s from its first bytes but is not a "+
				"complete image, so a provider would reject it with a less useful error. Re-export "+
				"or re-download it, then read it again.]",
			filePath, reason, mediaType)), nil
	}
	// F181 (R138): the byte cap above bounds the ENCODED size, which says nothing
	// about the decoded size — a legal 30000x30000 PNG is 0.87 MiB on disk and
	// 3.35 GiB decoded, and R138 measured this exact file being accepted. The
	// header-only probe (image.DecodeConfig) costs nothing on a bomb, so it runs
	// here, before the bytes become an image block, on the one path every Read
	// image takes.
	if reason := ImageGeometryError(data); reason != "" {
		return oversizedGeometryResult(filePath, reason), nil
	}
	// The caption is always far under one line, so it is never affected by the
	// line-oriented output budget; the base64 block is not text and must not be
	// run through readCapture (which would corrupt it at a "line" boundary).
	caption := fmt.Sprintf("[image %s · %s · %d bytes]", filePath, mediaType, len(data))
	if dims := imageDimensions(mediaType, data); dims != "" {
		caption = fmt.Sprintf("[image %s · %s · %d bytes · %s]", filePath, mediaType, len(data), dims)
	}
	return Result{Content: []llm.ContentBlock{
		llm.TextBlock(caption),
		llm.ImageBlock(mediaType, base64.StdEncoding.EncodeToString(data)),
	}}, nil
}

// imageIntegrityError reports why data is not a structurally complete image of
// mediaType, or "" when it is complete enough to hand to a provider.
//
// The checks stay deliberately shallow — container framing only, never a decode.
// They run on every Read of an image, so they must be O(1) in the payload: an
// end-of-container marker for the formats that have one, and the header probe
// (image.DecodeConfig, which reads dimensions and stops) to reject a truncated
// header. A full pixel decode would catch more corruption (a cut in the middle of
// PNG IDAT data leaves IEND intact) but costs a CPU-bound pass over megabytes on
// every read and would still reject images a provider accepts, since providers
// themselves only validate structure. Framing is where the cheap, high-value
// signal is: it is exactly what the 512-byte probe cannot see.
func imageIntegrityError(mediaType llm.ImageMediaType, data []byte) string {
	// Header probe, restricted to the formats the stdlib image package can parse.
	// WebP is deliberately excluded: there is no stdlib WebP decoder
	// (golang.org/x/image/webp is not a dependency), so DecodeConfig reports
	// "unknown format" for a perfectly good WebP and this check would reject every
	// one. WebP framing is validated from its RIFF header in the switch below.
	switch mediaType {
	case llm.ImagePNG, llm.ImageJPEG, llm.ImageGIF:
		if _, _, err := image.DecodeConfig(bytes.NewReader(data)); err != nil {
			return "its header is truncated or malformed"
		}
	}
	switch mediaType {
	case llm.ImagePNG:
		// Every conformant PNG ends with an (empty) IEND chunk. This used to test
		// the TYPE FIELD OF THE TRAILING 12 BYTES, which is allocation-free but
		// assumes IEND is the last thing in the file — an assumption real writers
		// break: XMP packets appended after IEND, ancillary chunks after IEND,
		// block-aligned zero padding. R83 measured seven such files that
		// image.DecodeConfig accepts and this probe refused, i.e. a clear local
		// error where the provider would have shown the picture.
		//
		// The question that actually matters is "does the file contain a complete
		// IEND chunk", not "is IEND the final chunk": trailing bytes make a file
		// larger, never truncated. Probing for the zero-length IEND chunk signature
		// keeps the O(n) scan (one bytes.Contains over at most MaxImageBytes, which
		// the R83 benchmark puts at 5.4 ms worst case) while accepting everything a
		// decoder accepts.
		if !bytes.Contains(data, pngIENDSignature) {
			return "it is missing its PNG end-of-image (IEND) chunk, so the file is cut short"
		}
	case llm.ImageJPEG:
		// JPEG is SOI … EOI. As with PNG, EOI need not be the LAST marker — MPO
		// files concatenate a second JPEG, XMP packets are appended after EOI, and
		// some encoders pad — so the scan is for the run marker anywhere past the
		// SOI rather than for a terminator at the end. FFD9 occurs only as EOI:
		// restart markers are FF D0-D7, and byte stuffing guarantees no FF D9
		// appears inside entropy-coded data.
		if !bytes.Contains(data[2:], []byte{0xFF, 0xD9}) {
			return "it is missing its JPEG end-of-image (EOI) marker, so the file is cut short"
		}
	case llm.ImageGIF:
		// The trailer is a single 0x3B byte after the last sub-block.
		if data[len(data)-1] != 0x3B {
			return "it is missing its GIF trailer, so the file is cut short"
		}
	case llm.ImageWebP:
		// WebP is RIFF-framed: the RIFF size field predicts the total length, so a
		// truncated file is caught by comparing it against what is on disk.
		if n := webpDeclaredSize(data); n > 0 && n != len(data) {
			return fmt.Sprintf("its RIFF header declares %d bytes but the file is %d bytes, so it is cut short", n, len(data))
		}
	}
	return ""
}

// oversizedImageResult is the single wording for "this image is over the per-image
// cap", shared by the pre-read size gate and the post-read double check so the two
// cannot drift apart. Declared in its own function to keep readImageResult's live
// body free of the format-verb machinery (a sibling test asserts that body).
//
// F190 (R150 finding 3): the advice used to be "`-resize 50%`", which is the right
// magnitude for the BYTE limit and says nothing about the pixel limit — halving a
// 30000x30000 PNG yields 15000x15000 = 225 MP, still over the 64 MP pixel gate, so
// following this message literally led straight into a second refusal. The advice
// now names a target that satisfies BOTH ceilings at once, so one edit reaches an
// acceptable file instead of two hops through two different gates.
//
// The number given is 8000, not MaxImageDim (16384), on purpose: 16384 is the
// per-SIDE ceiling and the pixel ceiling binds first for any roughly square image
// (16384x16384 = 268 MP, 4.2x over). Advising the looser of the two limits is what
// produced the dead end, so the message quotes the strictest shape that always
// passes — the square root of MaxImagePixels.
func oversizedImageResult(filePath string, size int) Result {
	return Errorf(fmt.Sprintf(
		"[image %s not shown — %d bytes exceeds the %d byte (%d MiB) per-image limit. "+
			"Shrink or crop it first and read the smaller file: aim for at most %d px on each side "+
			"(= %d MP, the pixel ceiling), e.g. ImageMagick `magick in.png -resize 8000x8000\\> out.png`, "+
			"then `pngquant` or a JPEG conversion to get under the byte limit too.]",
		filePath, size, llm.MaxImageBytes, llm.MaxImageBytes>>20,
		minSafestImageSide, MaxImagePixels/1_000_000))
}

// oversizedGeometryResult is the single wording for "this image decodes to more
// memory than the pipeline will spend", the pixel-side sibling of
// oversizedImageResult. reason comes from ImageGeometryError so the numbers and
// the rule live in one place.
//
// F190 (R150 finding 3): the advice used to say "resize to at most MaxImageDim
// (16384) px per side", which its own gate contradicts — 16384x16384 is 268 MP,
// 4.2x over MaxImagePixels, so an operator who followed it was refused again, and
// R150 measured exactly that (16384² and 12000² both REFUSED, only ≤8000²
// accepted). The advice names minSafestImageSide now: the largest square that the
// PIXEL gate accepts, which is also the shape most bombs have.
func oversizedGeometryResult(filePath, reason string) Result {
	return Errorf(fmt.Sprintf(
		"[image %s not shown — %s. The %d byte per-image limit bounds the ENCODED size, not the "+
			"decoded one, and decoding this would blow the memory budget for one picture. "+
			"Shrink or crop it first so that BOTH ceilings hold: at most %d px on each side AND at most "+
			"%d MP in total (e.g. ImageMagick `magick in.png -resize 8000x8000\\> out.png`), then read the "+
			"smaller file.]",
		filePath, reason, llm.MaxImageBytes, minSafestImageSide, MaxImagePixels/1_000_000))
}

// pngIENDSignature is a complete zero-length IEND chunk: the 4-byte length field,
// the type, and the CRC of type+data. Matching all 12 bytes (rather than the type
// alone) means a byte sequence inside compressed IDAT data cannot masquerade as
// the end-of-image marker. See imageIntegrityError for why the marker is searched
// for anywhere instead of only at the end of the file.
var pngIENDSignature = []byte{
	0x00, 0x00, 0x00, 0x00, // length 0
	'I', 'E', 'N', 'D',
	0xAE, 0x42, 0x60, 0x82, // CRC32("IEND"), the fixed value every PNG carries
}

// webpDeclaredSize returns the total file size a WebP's RIFF header declares
// (the little-endian u32 at offset 4, plus the 8 bytes of "RIFF" + size field),
// or 0 when the header is too short or is not RIFF-framed WebP.
func webpDeclaredSize(data []byte) int {
	if len(data) < 12 || !bytes.Equal(data[0:4], []byte("RIFF")) || !bytes.Equal(data[8:12], []byte("WEBP")) {
		return 0
	}
	return int(binary.LittleEndian.Uint32(data[4:8])) + 8
}

// imageDimensions returns a short "WxH" note for an image, or "" when the header
// cannot be read.
//
// It exists because file size and pixel count are independent: a 10000x10000 PNG
// of flat colour compresses far below the 5 MiB byte cap while still exceeding
// Anthropic's ~8000px per-side limit, so the READ succeeds and the provider
// rejects the request. The header probe is O(1) (image.DecodeConfig stops at the
// dimensions), so the geometry rides along in the caption the model already
// reads. Reported, not enforced: the bound differs per provider and per side (and
// is absent on some), so a hard local refusal would block reads that work
// everywhere today. The model — which can crop or resize — gets the number and
// decides.
//
// Only PNG/JPEG/GIF are probed, for the same reason imageIntegrityError skips
// WebP: no stdlib decoder means DecodeConfig cannot report its geometry, so WebP
// simply carries no dimension note.
func imageDimensions(mediaType llm.ImageMediaType, data []byte) string {
	switch mediaType {
	case llm.ImagePNG, llm.ImageJPEG, llm.ImageGIF:
	default:
		return ""
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return ""
	}
	return fmt.Sprintf("%dx%d px", cfg.Width, cfg.Height)
}

// isBinary reports whether data looks like a binary (non-text) file, using the
// common heuristic of a NUL byte in the first chunk.
func isBinary(data []byte) bool {
	n := len(data)
	if n > 8000 {
		n = 8000
	}
	for i := 0; i < n; i++ {
		if data[i] == 0 {
			return true
		}
	}
	return false
}

// NewWrite builds the Write tool: creates or overwrites a file.
func NewWrite() CoreTool {
	return Build(Spec{
		Name:        "Write",
		Description: "Writes a file to the local filesystem, creating parent directories and overwriting any existing file. Prefer Edit for modifying existing files.",
		Prompt:      "Provide the complete file contents — Write replaces the whole file.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"file_path": map[string]any{"type": "string", "description": "Path of the file to write."},
				"content":   map[string]any{"type": "string", "description": "Full contents to write."},
			},
			"required": []any{"file_path", "content"},
		},
		Run: runWrite,
	})
}

func runWrite(_ context.Context, input json.RawMessage, tc *ToolContext) (Result, error) {
	var in struct {
		FilePath string `json:"file_path"`
		Content  string `json:"content"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return Result{}, err
	}
	path := resolvePath(tc, in.FilePath)
	existed := false
	if info, err := os.Stat(path); err == nil {
		if info.IsDir() {
			return Errorf(fmt.Sprintf("Error: %s is an existing directory, not a file.", in.FilePath)), nil
		}
		existed = true
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return Errorf(fmt.Sprintf("Error creating directory: %v", err)), nil
		}
	}
	if err := os.WriteFile(path, []byte(in.Content), 0o644); err != nil {
		return Errorf(fmt.Sprintf("Error writing %s: %v", in.FilePath, err)), nil
	}
	verb := "Created"
	if existed {
		verb = "Overwrote"
	}
	return Text(fmt.Sprintf("%s %s (%d bytes)", verb, in.FilePath, len(in.Content))), nil
}

// NewEdit builds the Edit tool: exact string replacement with uniqueness check.
func NewEdit() CoreTool {
	return Build(Spec{
		Name:        "Edit",
		Description: "Performs an exact string replacement in a file. old_string must match exactly once unless replace_all is set. Read the file first so old_string matches precisely.",
		Prompt:      "old_string must match the file exactly (whitespace included) and be unique unless replace_all is true. new_string must differ from old_string.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"file_path":   map[string]any{"type": "string", "description": "Path of the file to edit."},
				"old_string":  map[string]any{"type": "string", "description": "Exact text to replace."},
				"new_string":  map[string]any{"type": "string", "description": "Replacement text."},
				"replace_all": map[string]any{"type": "boolean", "description": "Replace all occurrences."},
			},
			"required": []any{"file_path", "old_string", "new_string"},
		},
		Run: runEdit,
	})
}

func runEdit(_ context.Context, input json.RawMessage, tc *ToolContext) (Result, error) {
	var in struct {
		FilePath   string `json:"file_path"`
		OldString  string `json:"old_string"`
		NewString  string `json:"new_string"`
		ReplaceAll bool   `json:"replace_all"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return Result{}, err
	}
	if in.OldString == "" {
		// Same hole as MultiEdit: Count(content, "") is len+1 and
		// ReplaceAll(content, "", new) inserts new_string between every
		// character (R75).
		return Errorf("Error: old_string must not be empty"), nil
	}
	if in.OldString == in.NewString {
		return Errorf("Error: old_string and new_string are identical"), nil
	}
	path := resolvePath(tc, in.FilePath)
	data, err := os.ReadFile(path)
	if err != nil {
		return Errorf(fmt.Sprintf("Error reading %s: %v", in.FilePath, err)), nil
	}
	content := string(data)
	count := strings.Count(content, in.OldString)
	if count == 0 {
		return Errorf(fmt.Sprintf("Error: old_string not found in %s", in.FilePath)), nil
	}
	if count > 1 && !in.ReplaceAll {
		return Errorf(fmt.Sprintf("Error: old_string is not unique in %s (%d matches); add context or set replace_all", in.FilePath, count)), nil
	}
	var updated string
	if in.ReplaceAll {
		updated = strings.ReplaceAll(content, in.OldString, in.NewString)
	} else {
		updated = strings.Replace(content, in.OldString, in.NewString, 1)
	}
	if err := os.WriteFile(path, []byte(updated), 0o644); err != nil {
		return Errorf(fmt.Sprintf("Error writing %s: %v", in.FilePath, err)), nil
	}
	return Text(fmt.Sprintf("Edited %s (%d replacement(s))", in.FilePath, count)), nil
}
