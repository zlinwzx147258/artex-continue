package tool

// F182 — R138's silent degradation on the Read path.
//
// llm.IsValidImageMediaType is the list of formats the model adapters can carry
// (png/jpeg/gif/webp). Anything else that is nevertheless a real PICTURE used to
// fall through to the generic "[binary file … not shown]" notice, which tells the
// model nothing: not that the file is an image, not which format, not that the
// format is unsupported, and not what to do next. The model's only sane reading
// of that notice is "some bytes I was not given", so it reported the picture
// unreadable — or worse, guessed at its contents.
//
// The MCP path (mcp/content.go) already answered this correctly for embedded
// payloads; this file gives the Read path the same vocabulary, and gives the
// upload manifest (server/chatupload.go) the same facts, so all three surfaces
// say one thing instead of three.
//
// Why hand-rolled magic numbers here instead of http.DetectContentType: Go's
// sniffer does not place any of these five formats in the llm whitelist, and for
// TIFF/HEIC/AVIF it returns "application/octet-stream" — it cannot even name
// them. Naming the format is half the value of the notice, so the signatures are
// matched exactly instead of guessed from a generic verdict.

import (
	"encoding/binary"
	"fmt"
)

// Unsupported picture formats, named the way a person would say them.
const (
	imgFmtBMP  = "BMP"
	imgFmtTIFF = "TIFF"
	imgFmtHEIC = "HEIC"
	imgFmtHEIF = "HEIF"
	imgFmtAVIF = "AVIF"
	imgFmtICO  = "ICO"
)

// bmpDIBHeaderSizes are the BITMAPINFOHEADER variants a BMP may carry (including
// BITMAPCOREHEADER 12 and V4/V5). A known DIB size is necessary but not sufficient:
// see isBMP for the fields that make the claim falsifiable.
var bmpDIBHeaderSizes = map[uint32]bool{12: true, 40: true, 52: true, 56: true, 64: true, 108: true, 124: true}

// bmpFileHeaderLen is the length of every BMP's BITMAPFILEHEADER, which precedes the
// DIB header; it is also where bfSize/bfOffBits live.
const bmpFileHeaderLen = 14

// icoHeaderLen / icoDirEntryLen are the ICONDIR header and one ICONDIRENTRY.
const (
	icoHeaderLen    = 6
	icoDirEntryLen  = 16
	icoFirstEntryAt = icoHeaderLen + icoDirEntryLen // 22: header + the first entry
	icoMaxEntries   = 255
)

// isobmffBrands maps the major brand of an ISO-BMFF "ftyp" box to a format name.
// HEIC is the Apple still-image container; HEIF is the generic one; AVIF is the
// AV1-based variant. A video container (isom/mp42/…) is deliberately absent: it
// is not a still picture and must keep the generic binary notice.
var isobmffBrands = map[string]string{
	"heic": imgFmtHEIC, "heix": imgFmtHEIC, "hevc": imgFmtHEIC, "hevx": imgFmtHEIC,
	"heim": imgFmtHEIC, "heis": imgFmtHEIC, "hevm": imgFmtHEIC, "hevs": imgFmtHEIC,
	"mif1": imgFmtHEIF, "msf1": imgFmtHEIF,
	"avif": imgFmtAVIF, "avis": imgFmtAVIF,
}

// UnsupportedImageSniffBytes is the sniff window a caller should read when it does
// not read the whole file. It is a convenience upper bound, not a requirement: every
// signature in this file is decided from the first 22 bytes plus the file's own size
// (see UnsupportedImageFormatNameOf), so a caller passing any prefix of at least 22
// bytes gets the same verdict the whole-file caller gets — for every format, and for
// every legal ICO entry count. It is left at the largest possible ICONDIR
// (6 + 16*255) so a caller may also inspect directory entries without inventing a
// second constant.
const UnsupportedImageSniffBytes = icoHeaderLen + icoDirEntryLen*icoMaxEntries

// UnsupportedImageFormatName reports the human name of the picture format of head
// when head is a real image the llm adapters cannot carry ("BMP", "TIFF", …), or ""
// when it is not such a picture, for a caller that holds the WHOLE file.
func UnsupportedImageFormatName(head []byte) string {
	return UnsupportedImageFormatNameOf(head, int64(len(head)))
}

// UnsupportedImageFormatNameOf is UnsupportedImageFormatName for a caller that holds
// only a prefix of a file whose size it knows (the upload manifest reads a window;
// the Read path's size gate does the same before touching the payload).
//
// The verdict is a function of (the bytes in head, fileSize) and nothing else — in
// particular not of len(head), because the two callers read different lengths of the
// same file and must still agree:
//
//   - a 40-byte blob that merely begins "BM" and happens to have 40 at offset 14 is
//     NOT a picture: its BITMAPFILEHEADER claims a total size smaller than the 14+40
//     bytes its own headers need (R145). bfSize at offset 2 is the file's own length
//     and bfOffBits at offset 10 says where the pixels start; both live in the first
//     14 bytes, so a real bitmap is recognisable from a prefix and a fake one is
//     falsifiable from the same prefix.
//   - the ICONDIR's 6+16*count directory must fit the FILE (fileSize), not the window
//     the caller happened to read — that conflation is what made a 32-entry .ico Read
//     as a picture and a bare path in the manifest (R145/F182).
func UnsupportedImageFormatNameOf(head []byte, fileSize int64) string {
	switch {
	case isBMP(head, fileSize):
		return imgFmtBMP
	case isTIFF(head):
		return imgFmtTIFF
	case isICO(head, fileSize):
		return imgFmtICO
	}
	if brand := isobmffBrand(head); brand != "" {
		return brand
	}
	return ""
}

// isBMP matches a BITMAPFILEHEADER whose own numbers agree with the file it describes.
//
// R145's false positive was 40 arbitrary bytes with 'B','M' in front and 40 at offset
// 14: no field of the header was cross-checked, so the claim was unfalsifiable. The
// checks below use only the 14-byte header plus the file's size, and each one is a
// statement a real bitmap satisfies by construction:
//
//   - bfSize (offset 2) is the file's own length, so it must EQUAL the file on disk.
//     This is the decisive field and the reason it is used rather than the reserved
//     words at offset 6 (R145 noted many encoders leave those zero, so they cannot be
//     required) or bfOffBits alone: bfSize is in the first six bytes, both callers know
//     the real size, and an exact comparison cannot be satisfied by inflating a claim.
//     ">=" would have been the weak version — an attacker just declares a huge bfSize.
//     A truncated bitmap therefore gets the generic binary notice, not the picture
//     notice: the file is corrupt, so underclaiming its format is the honest answer.
//   - bfSize must at least cover the file header and the DIB header it declares.
//   - bfOffBits (offset 10) must land after both headers and inside the file. A
//     header-only bitmap (bfSize == headers, no pixel payload declared) may leave it 0
//     — that field carries no information in such a file.
//   - the DIB header size at offset 14 must be one of the known variants.
//
// F196 (R155) closed two holes left in this function:
//
//  1. `fileSize <= 0` — the preceding fix wrote `fileSize > 0 && bfSize != fileSize`,
//     so an UNKNOWN size silently skipped the one decisive check and any 54-byte
//     blob that merely spelled a consistent-looking header was announced as a
//     picture. R145's false positive came back through that side door. A verdict
//     that cannot be cross-checked is not a verdict: with no file size there is
//     nothing to compare bfSize against, so the honest answer is "not a picture"
//     and the caller keeps the generic binary notice. (Every real caller has a size:
//     Read passes the Stat size, the manifest passes fi.Size(), and the whole-file
//     entry point passes len(head). The only way to arrive here with 0 is a failed
//     Stat, which yields exactly the file we cannot judge.)
//  2. `bfSize == 0` — old encoders leave the field unset. The previous `bfSize <
//     headers` test rejected those files outright, so a real 128 MiB BMP fell
//     through to os.ReadFile and was read in full before being answered with one
//     sentence — the R78/F185 allocation guard was bypassed by a legal field value.
//     Such a file IS a picture (just not a size-checkable one): it is recognised
//     from the header fields that carry real information — the DIB's dimensions and
//     bit depth, and bfOffBits — and the pixel payload is bounded by the file size
//     we know. The DIB plausibility checks live only on this branch: the bfSize
//     branch already cross-checks the claim against the file, which is stronger.
func isBMP(b []byte, fileSize int64) bool {
	if len(b) < bmpFileHeaderLen+4 || b[0] != 'B' || b[1] != 'M' {
		return false
	}
	bfSize := uint64(binary.LittleEndian.Uint32(b[2:6]))
	bfOffBits := uint64(binary.LittleEndian.Uint32(b[10:14]))
	dibSize := uint64(binary.LittleEndian.Uint32(b[14:18]))
	if !bmpDIBHeaderSizes[uint32(dibSize)] {
		return false
	}
	headers := uint64(bmpFileHeaderLen) + dibSize
	// F196 ①: an unknown file size means no cross-check is possible — refuse to name
	// the format rather than name it on an unfalsifiable claim.
	if fileSize <= 0 {
		return false
	}
	// F196 ②: bfSize 0 == "unstated" (old encoders), not "too small". Recognise the
	// geometry instead and keep the payload inside the file, so an oversized bitmap
	// is still identifiable from its 512-byte head by the R78 pre-read guard.
	if bfSize == 0 {
		if !bmpDIBPlausible(b, dibSize) {
			return false
		}
		// The declared headers must fit the file. Below that the file cannot be the
		// bitmap it claims, whatever else it says.
		if uint64(fileSize) < headers {
			return false
		}
		if bfOffBits == 0 {
			// Offset unstated (both fields unset by the same old encoder). The pixels,
			// if any, follow the headers — and the headers do fit, so the file is
			// consistent with the geometry that was just checked. Nothing here can
			// contradict it, so the picture is recognised; the payload size is bounded
			// by the file, which is what the allocation guard needs.
			return true
		}
		return bfOffBits >= headers && bfOffBits <= uint64(fileSize)
	}
	if bfSize < headers {
		return false
	}
	// bfSize must be the file we are looking at. A caller passing a prefix still knows
	// the real size, so this holds for both callers.
	if bfSize != uint64(fileSize) {
		return false
	}
	// A header-only bitmap (no pixel payload declared) may leave bfOffBits 0 — that
	// field carries no information when there are no pixels.
	if bfSize == headers {
		return bfOffBits == 0 || bfOffBits == headers
	}
	return bfOffBits >= headers && bfOffBits <= bfSize
}

// bmpDIBPlausible reports whether the DIB header describes an image a real encoder
// could emit. It exists for the bfSize==0 branch above, where the file-length field
// carries no information and the geometry is the only falsifiable part of the claim.
//
// Checked fields (BITMAPINFOHEADER family and its V4/V5 extensions, all at the same
// offsets): width must be positive, height must be non-zero (negative means a
// top-down bitmap, which is legal), planes must be 1, and the bit count must be one
// of the depths a bitmap actually uses. BITMAPCOREHEADER (12) stores the same four
// facts as uint16 at offsets 18/20/22/24 instead of uint32/u16 at 18/22/26/28, so it
// gets its own offset set.
func bmpDIBPlausible(b []byte, dibSize uint64) bool {
	if dibSize == 12 { // BITMAPCOREHEADER: bcWidth, bcHeight, bcPlanes, bcBitCount
		if len(b) < 26 {
			return false
		}
		width := binary.LittleEndian.Uint16(b[18:20])
		height := binary.LittleEndian.Uint16(b[20:22])
		planes := binary.LittleEndian.Uint16(b[22:24])
		bits := binary.LittleEndian.Uint16(b[24:26])
		return width > 0 && height > 0 && planes == 1 && bmpBitCounts[bits]
	}
	// BITMAPINFOHEADER and later: biWidth(int32), biHeight(int32), biPlanes(u16),
	// biBitCount(u16).
	if len(b) < 30 {
		return false
	}
	width := int32(binary.LittleEndian.Uint32(b[18:22]))
	height := int32(binary.LittleEndian.Uint32(b[22:26]))
	planes := binary.LittleEndian.Uint16(b[26:28])
	bits := binary.LittleEndian.Uint16(b[28:30])
	return width > 0 && height != 0 && planes == 1 && bmpBitCounts[bits]
}

// bmpBitCounts are the colour depths a BMP may declare (1/2/4/8 indexed, 16/24/32
// true colour; 0 is rejected here because it means "unset", which is the shape a
// fabricated header misses).
var bmpBitCounts = map[uint16]bool{1: true, 2: true, 4: true, 8: true, 16: true, 24: true, 32: true}

// isTIFF matches either byte order mark: "II*\0" (little-endian) or "MM\0*".
func isTIFF(b []byte) bool {
	if len(b) < 8 {
		return false
	}
	return (b[0] == 'I' && b[1] == 'I' && b[2] == 0x2A && b[3] == 0x00) ||
		(b[0] == 'M' && b[1] == 'M' && b[2] == 0x00 && b[3] == 0x2A)
}

// isICO matches an ICONDIR (reserved 0, type 1) whose declared directory fits the file
// on disk, plus — when the caller's window reaches it — a first ICONDIRENTRY whose fixed
// fields are not impossible. An ICO embeds PNG or DIB payloads, so it is a real picture
// even though DetectContentType calls it image/x-icon (not in the whitelist).
//
// The directory-fit test uses fileSize, never len(b): validating against the window made
// the verdict depend on how much the caller had read, so a 32-entry icon was a picture to
// Read (whole file) and a bare path to the manifest (512 bytes) — one surface silently
// degraded.
//
// What this deliberately does NOT require: that the first entry point at image data that
// exists (dwBytesInRes > 0, dwImageOffset < fileSize). An ICONDIR is not self-describing
// the way a BITMAPFILEHEADER is — there is no file-length field to cross-check — so
// requiring the payload to be present would call a truncated icon "not a picture" and
// send the model an anonymous blob instead of "this is an ICO you cannot see". The
// residual false positive is therefore a file that starts 00 00 01 00, declares 1..255
// entries, is long enough to hold that directory, and whose first entry has bReserved 0,
// wPlanes <= 1 and a plausible wBitCount; that is the tolerance R145 accepted for the
// ICO case, and the entry checks below still reject near-miss junk.
func isICO(b []byte, fileSize int64) bool {
	if fileSize <= 0 || len(b) < icoHeaderLen || b[0] != 0 || b[1] != 0 || b[2] != 1 || b[3] != 0 {
		return false
	}
	count := int(binary.LittleEndian.Uint16(b[4:6]))
	if count < 1 || count > icoMaxEntries {
		return false
	}
	if fileSize < int64(icoHeaderLen+icoDirEntryLen*count) {
		return false
	}
	if len(b) < icoFirstEntryAt {
		return true // the window stops short of the first entry; the header is all we have
	}
	e := b[icoHeaderLen:icoFirstEntryAt]
	// ICONDIRENTRY fixed fields: bReserved must be 0, wPlanes is 0 or 1, and wBitCount
	// is one of the depths an icon actually uses (0 for PNG-compressed entries whose
	// depth is in the PNG, 32 for a typical RGBA icon).
	return e[3] == 0 && binary.LittleEndian.Uint16(e[4:6]) <= 1 && icoBitCounts[binary.LittleEndian.Uint16(e[6:8])]
}

// icoBitCounts are the colour depths an ICONDIRENTRY may declare.
var icoBitCounts = map[uint16]bool{0: true, 1: true, 4: true, 8: true, 16: true, 24: true, 32: true}

// isobmffBrand matches an ISO-BMFF "ftyp" box whose major brand is a still picture.
func isobmffBrand(b []byte) string {
	if len(b) < 12 {
		return ""
	}
	if binary.BigEndian.Uint32(b[0:4]) < 12 || string(b[4:8]) != "ftyp" {
		return ""
	}
	return isobmffBrands[string(b[8:12])]
}

// UnsupportedImageNotice is the Read tool's model-facing sentence for a picture it
// cannot hand over. It is deliberately the same shape as the MCP path's notice
// (mcp/content.go): "[… not shown — … are not one of the image formats the model
// providers accept (png/jpeg/gif/webp); convert it first]". Every clause earns its
// place — the model must learn (1) this is an image, (2) which format, (3) that the
// format is unsupported so it cannot see it, and (4) the way out — because the old
// "[binary file … not shown]" said none of these and the model filled the silence
// with a guess.
//
// F190 (R150 finding 3): the conversion advice used to stop at "convert it to
// PNG/JPEG", which is only half an answer. A 30000x30000 BMP is refused HERE for
// being BMP; the same picture converted to PNG is still refused by the pixel gate
// downstream, so the model performed the suggested edit, retried, and hit a second
// wall. The advice now states the destination's own limits, so the conversion it
// asks for is one that will actually be accepted.
func UnsupportedImageNotice(displayPath string, size int64, format string) string {
	limits := fmt.Sprintf("at most %d px on each side and %d MP in total",
		minSafestImageSide, MaxImagePixels/1_000_000)
	return fmt.Sprintf(
		"[image %s not shown — %d bytes of %s is a picture, but %s is not one of the image formats "+
			"the model providers accept (png/jpeg/gif/webp), so you cannot see it. "+
			"Convert it to PNG/JPEG first (e.g. `magick \"%s\" out.png`) AND confirm the result is %s — "+
			"converting alone does not shrink a very large picture, and one that big is refused for its "+
			"dimensions. Then read the smaller file. "+
			"Do not describe the picture: none of its pixels were returned to you.]",
		displayPath, size, format, format, displayPath, limits)
}

// UnsupportedImageManifestNote is the upload manifest's equivalent of
// UnsupportedImageNotice — same four facts, in the Chinese voice the rest of the
// manifest uses, so the model meets one story in both places: it is a picture, it
// is a BMP/TIFF/…, Read cannot return it, ask the user for PNG/JPEG.
func UnsupportedImageManifestNote(format string) string {
	return fmt.Sprintf("该文件是 %s 图片，本工具不支持读取该格式（Read 只会返回“不支持”，看不到任何画面）；"+
		"请让用户转换为 PNG/JPEG 后再发。", format)
}
