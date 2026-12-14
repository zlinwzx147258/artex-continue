package server

// F182 — R138's second silent degradation: the upload manifest handed the model a
// BARE PATH for BMP/TIFF/HEIC/AVIF/ICO. The user saw a thumbnail, so they believed
// the picture had been sent; the model saw "…/uploads/x.bmp" with no label at all
// and could not even tell it was an image, let alone that Read would refuse it.
//
// The manifest now classifies those files as attUnsupportedImage and says the same
// four things the Read notice says: it is a picture, which format, this tool cannot
// read it, convert to PNG/JPEG.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// f182UnsupportedFixtures are minimal-but-genuine headers for the five formats —
// the same shapes the Read-side test uses, kept independent so a change to one
// surface's fixture cannot mask a divergence in the other.
func f182UnsupportedFixtures() map[string][]byte {
	bmp := make([]byte, 54)
	copy(bmp, "BM")
	bmp[2] = 54
	bmp[14] = 40
	bmp[18], bmp[22], bmp[26], bmp[28] = 1, 1, 1, 24

	tiff := make([]byte, 16)
	copy(tiff, "II")
	tiff[2], tiff[3] = 0x2A, 0x00
	tiff[4] = 8

	ico := make([]byte, 22)
	ico[2], ico[3] = 1, 0
	ico[4], ico[5] = 1, 0
	ico[10] = 1

	mk := func(brand string) []byte {
		b := make([]byte, 24)
		b[3] = 20
		copy(b[4:], "ftyp")
		copy(b[8:], brand)
		copy(b[16:], brand)
		return b
	}
	return map[string][]byte{
		"pic.bmp":  bmp,
		"pic.tiff": tiff,
		"pic.heic": mk("heic"),
		"pic.avif": mk("avif"),
		"pic.ico":  ico,
	}
}

// TestManifestLabelsUnsupportedImages — before F182 each of these produced a bare
// path line; now each must be announced as a picture whose format Read refuses,
// with the conversion advice attached.
func TestManifestLabelsUnsupportedImages(t *testing.T) {
	dir := t.TempDir()
	atts := make([]chatAttachment, 0, 5)
	wantFormat := map[string]string{
		"pic.bmp": "BMP", "pic.tiff": "TIFF", "pic.heic": "HEIC",
		"pic.avif": "AVIF", "pic.ico": "ICO",
	}
	for name, data := range f182UnsupportedFixtures() {
		p := writeFixture(t, dir, name, data)
		atts = append(atts, attFor(p, int64(len(data))))
	}
	msg := composeAgentMessage("看图", atts, dir)
	t.Logf("F182 manifest:\n%s", msg)

	for name, format := range wantFormat {
		line := lineFor(msg, name)
		if line == "" {
			t.Fatalf("%s missing from manifest:\n%s", name, msg)
		}
		// (a) it is a picture
		if !strings.Contains(line, "图片") {
			t.Errorf("%s: manifest does not say this is an image: %q", name, line)
		}
		// (b) the format is named
		if !strings.Contains(line, format) {
			t.Errorf("%s: manifest does not name the format %s: %q", name, format, line)
		}
		// (c) unsupported + (d) the way out
		if !strings.Contains(line, "不支持") {
			t.Errorf("%s: manifest does not say the format is unsupported: %q", name, line)
		}
		if !strings.Contains(line, "PNG/JPEG") {
			t.Errorf("%s: manifest does not ask for a PNG/JPEG conversion: %q", name, line)
		}
		// The must-Read label would be a lie here: Read cannot return this picture.
		if strings.Contains(line, "必须调用 Read") {
			t.Errorf("%s: unsupported image must not carry the must-Read promise: %q", name, line)
		}
	}
}

// TestManifestUnsupportedImageNotSilentlyDropped — the file must still be listed.
// Hiding it would be a third silence: the user attached something and the model
// would not know it exists at all.
func TestManifestUnsupportedImageNotSilentlyDropped(t *testing.T) {
	dir := t.TempDir()
	p := writeFixture(t, dir, "logo.bmp", f182UnsupportedFixtures()["pic.bmp"])
	msg := composeAgentMessage("看图", []chatAttachment{attFor(p, 54)}, dir)
	if !strings.Contains(msg, "logo.bmp") {
		t.Fatalf("unsupported image vanished from the manifest:\n%s", msg)
	}
	if !strings.Contains(msg, "用户上传的附件") {
		t.Fatalf("manifest header missing:\n%s", msg)
	}
}

// TestSupportedImagesKeepMustReadLabel — the F182 branch must not steal from the
// supported path: a real PNG still gets the picture label and no refusal.
//
// F370 (R361 P0-1) changed WHICH sentence the label carries, not whether it
// exists: the pixels now travel with the message, so "必须调用 Read" became false
// and was replaced by "画面已随本条消息直接送达". What must survive is that the
// line (a) still calls it a picture, (b) still carries the absolute path Read/Bash
// use, and (c) still does not call a supported picture unsupported.
func TestSupportedImagesKeepMustReadLabel(t *testing.T) {
	dir := t.TempDir()
	png := writeFixture(t, dir, "ok.png", f119PNGBytes(t))
	msg := composeAgentMessage("看图", []chatAttachment{attFor(png, 88)}, dir)
	line := lineFor(msg, "ok.png")
	if !strings.Contains(line, "图片附件") {
		t.Fatalf("supported PNG lost its picture label: %q", line)
	}
	// F370: the picture is delivered with the turn, so the line must say so — and
	// must NOT still tell the model it has to Read to see anything.
	if !strings.Contains(line, "已随本条消息") {
		t.Fatalf("supported PNG must say the picture travels with the message: %q", line)
	}
	if strings.Contains(line, "必须调用 Read") || strings.Contains(line, "不含像素") {
		t.Fatalf("manifest still claims pixels only arrive via Read — false since F370: %q", line)
	}
	if strings.Contains(line, "不支持") {
		t.Fatalf("supported PNG must not be called unsupported: %q", line)
	}
}

// TestAttachmentKindUnsupportedClassification pins the kind so the switch in
// composeAgentMessage cannot silently fall through to the bare-path branch.
func TestAttachmentKindUnsupportedClassification(t *testing.T) {
	dir := t.TempDir()
	for name, data := range f182UnsupportedFixtures() {
		p := writeFixture(t, dir, name, data)
		kind, note := attachmentKind(p)
		if kind != attUnsupportedImage {
			t.Errorf("%s: kind=%d, want attUnsupportedImage(%d)", name, kind, attUnsupportedImage)
		}
		if note == "" {
			t.Errorf("%s: no note — the model would get a bare path again", name)
		}
	}
	// A video container is not a still picture and must stay an ordinary file.
	vid := make([]byte, 24)
	vid[3] = 20
	copy(vid[4:], "ftypisom")
	copy(vid[8:], "isom")
	vp := writeFixture(t, dir, "clip.mp4", vid)
	if kind, _ := attachmentKind(vp); kind != attOther {
		t.Fatalf("mp4 classified as kind=%d, want attOther", kind)
	}
	// A text file whose name looks like an image stays a text file.
	txt := writeFixture(t, dir, "fake.png", []byte("just text\n"))
	if kind, _ := attachmentKind(txt); kind != attOther {
		t.Fatalf("text named .png classified as kind=%d, want attOther", kind)
	}
	if _, err := os.Stat(txt); err != nil {
		t.Fatal(err)
	}
	_ = filepath.Base(txt)
}
