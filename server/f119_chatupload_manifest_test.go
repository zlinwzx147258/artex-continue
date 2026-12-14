package server

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// f119PNG is a structurally complete 64x64 PNG (IEND present), so it passes the
// same sniff Read uses.
const f119PNG = "iVBORw0KGgoAAAANSUhEUgAAAEAAAABAAQMAAACQp+OdAAAAA1BMVEX///+nxBvIAAAAEUlEQVR4nGP4z8DAwMDAxAQAEgAB/5b2jQAAAABJRU5ErkJggg=="

// writeFixture writes an attachment where chatUpload actually lands it: baseDir +
// "uploads/" + name (chatAttachment.Path is relative to the agent CWD, which is
// what composeAgentMessage joins onto). Writing it elsewhere would leave
// attachmentKind unable to open the file and every image would silently take the
// "other" branch — a test that passes while proving nothing.
func writeFixture(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	up := filepath.Join(dir, "uploads")
	if err := os.MkdirAll(up, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(up, name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// attFor builds the attachment entry chatUpload produces for a fixture.
func attFor(p string, size int64) chatAttachment {
	return chatAttachment{Name: filepath.Base(p), Path: "uploads/" + filepath.Base(p), Size: size, Abs: p}
}

func f119PNGBytes(t *testing.T) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(f119PNG)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestComposeAgentMessageMarksImagesMustRead — R65's negative control: the
// manifest is TEXT, so an uploaded picture reaches the model only when the model
// calls Read. The old wording ("需要时用 Read/Bash 查看") let a model that judged the
// picture optional skip it, and the user — who saw an attachment chip — believed
// the image had been sent. An image attachment must therefore be named as a
// picture and marked as a required Read, not lumped in with text files.
func TestComposeAgentMessageMarksImagesMustRead(t *testing.T) {
	dir := t.TempDir()
	png := writeFixture(t, dir, "shot.png", f119PNGBytes(t))
	txt := writeFixture(t, dir, "notes.txt", []byte("hello"))

	msg := composeAgentMessage("看下我的图", []chatAttachment{
		attFor(png, 88),
		attFor(txt, 5),
	}, dir)

	if !strings.Contains(msg, "看下我的图") {
		t.Fatal("user text was dropped from the message")
	}
	if !strings.Contains(msg, png) || !strings.Contains(msg, txt) {
		t.Fatalf("manifest must carry absolute paths for both files:\n%s", msg)
	}
	imgLine, txtLine := lineFor(msg, png), lineFor(msg, txt)
	if !strings.Contains(imgLine, "图片附件") || !strings.Contains(imgLine, "Read") {
		t.Fatalf("image attachment not marked as a required Read:\n%s", imgLine)
	}
	if strings.Contains(txtLine, "图片附件") {
		t.Fatalf("text attachment wrongly labelled as a picture:\n%s", txtLine)
	}
}

// TestComposeAgentMessageSniffsContentNotExtension — the label must follow what
// Read will do, which is decided by the BYTES (Read sniffs with
// http.DetectContentType, not the extension). A text file named .png must NOT be
// promised as a picture: the model would Read it expecting pixels and get HTML,
// which is the same false confidence in the opposite direction.
//
// A truly truncated PNG is the opposite case and is still labelled: it sniffs as
// image/png, so Read takes the image path and refuses it with a message that names
// the file and says to re-export it. That refusal is exactly the signal we want the
// model to obtain, so suppressing the label there would hide a broken picture
// instead of surfacing it.
func TestComposeAgentMessageSniffsContentNotExtension(t *testing.T) {
	dir := t.TempDir()
	fake := writeFixture(t, dir, "fake.png", []byte("<html><body>not an image</body></html>"))
	truncated := writeFixture(t, dir, "cut.png", f119PNGBytes(t)[:20])

	msg := composeAgentMessage("files", []chatAttachment{
		attFor(fake, 36),
		attFor(truncated, 20),
	}, dir)

	if strings.Contains(lineFor(msg, fake), "图片附件") {
		t.Fatalf("HTML renamed .png must not be promised as a readable picture:\n%s", lineFor(msg, fake))
	}
	if !strings.Contains(lineFor(msg, truncated), "图片附件") {
		t.Fatalf("a truncated PNG sniffs as an image; Read must be told to surface it:\n%s", lineFor(msg, truncated))
	}
}

// TestComposeAgentMessageNoAttachmentsUnchanged — the no-attachment path must stay
// byte-identical to the user's text (regression guard: this string is what gets
// persisted as the user turn).
func TestComposeAgentMessageNoAttachmentsUnchanged(t *testing.T) {
	if got := composeAgentMessage("plain", nil, "/tmp"); got != "plain" {
		t.Fatalf("no attachments must return the message unchanged, got %q", got)
	}
}

// TestAttachmentKindWarnsOnlyWhenReadWouldRefuse — the warning must fire exactly
// when the picture cannot reach the model (over the per-image cap), and stay
// silent for a picture that Read will happily return. A warning that fired on
// every image would be ignored; one that never fired would leave R65's silent
// case in place.
func TestAttachmentKindWarnsOnlyWhenReadWouldRefuse(t *testing.T) {
	dir := t.TempDir()
	ok := writeFixture(t, dir, "ok.png", f119PNGBytes(t))
	big := writeFixture(t, dir, "big.png", append(f119PNGBytes(t), make([]byte, 6<<20)...))

	if kind, note := attachmentKind(ok); kind != attImage || note != "" {
		t.Fatalf("readable image: kind=%d note=%q, want attImage with no note", kind, note)
	}
	kind, note := attachmentKind(big)
	if kind != attImage {
		t.Fatalf("oversized image should still be classified as an image, got kind=%d", kind)
	}
	if note == "" {
		t.Fatal("oversized image silently produced no warning — the model will never see it")
	}
	if !strings.Contains(note, "上限") {
		t.Fatalf("warning should name the limit, got %q", note)
	}
	txt := writeFixture(t, dir, "a.txt", []byte("x"))
	if kind, note := attachmentKind(txt); kind != attOther || note != "" {
		t.Fatalf("text file: kind=%d note=%q, want attOther with no note", kind, note)
	}
	// A path that does not exist must not panic or fabricate a picture.
	if kind, note := attachmentKind(filepath.Join(dir, "nope.png")); kind != attOther || note != "" {
		t.Fatalf("missing file: kind=%d note=%q", kind, note)
	}
}

// lineFor returns the manifest line mentioning p ("" when absent).
func lineFor(manifest, p string) string {
	for _, l := range strings.Split(manifest, "\n") {
		if strings.Contains(l, p) {
			return l
		}
	}
	return ""
}
