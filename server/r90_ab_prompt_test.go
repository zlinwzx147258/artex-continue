package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFileForProbe(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// R90 A/B (server side): the per-turn upload manifest text, rendered by the real
// composeAgentMessage. Companion probe in package agent renders the standing
// system prompt.
//
// Identical in both trees, so the pre-fix (HEAD) and post-fix (working tree, F143)
// renders can be diffed without git stash — the working tree carries other groups'
// in-flight edits, so HEAD is materialised into a separate tree instead.
func TestR90ABRenderManifest(t *testing.T) {
	base := t.TempDir()
	atts := []chatAttachment{
		{Name: "pic.png", Path: "uploads/pic.png", Size: 12420},
		{Name: "notes.txt", Path: "uploads/notes.txt", Size: 40},
	}
	// The text attachment must exist on disk for attachmentKind to classify it;
	// the image is classified by its first bytes, which we write here.
	writeTinyPNG(t, base+"/uploads/pic.png")
	writeTinyText(t, base+"/uploads/notes.txt")

	manifest := composeAgentMessage("帮我看看这张图", atts, base)
	t.Logf("R90-AB-MANIFEST-START\n%s\nR90-AB-MANIFEST-END", manifest)
	t.Logf("R90-AB manifest: len=%d 图片附件=%v 必须调用 Read=%v 不含像素=%v 需要时用 Read/Bash=%v",
		len(manifest),
		strings.Contains(manifest, "图片附件"),
		strings.Contains(manifest, "必须调用 Read"),
		strings.Contains(manifest, "不含像素"),
		strings.Contains(manifest, "需要时用 Read/Bash"))

	for _, probe := range []string{"data:image/", "iVBORw0KGgo", ";base64,"} {
		if strings.Contains(manifest, probe) {
			t.Errorf("manifest carries %q — it must be paths only", probe)
		}
	}
}

// writeTinyPNG writes a minimal but structurally complete 1x1 PNG, so the content
// sniffer in attachmentKind classifies it as an image in BOTH trees.
func writeTinyPNG(t *testing.T, path string) {
	t.Helper()
	raw := []byte{
		0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a,
		0, 0, 0, 13, 'I', 'H', 'D', 'R',
		0, 0, 0, 1, 0, 0, 0, 1, 8, 6, 0, 0, 0, 0x1f, 0x15, 0xc4, 0x89,
		0, 0, 0, 10, 'I', 'D', 'A', 'T', 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00, 0x05, 0x00, 0x01,
		0x0d, 0x0a, 0x2d, 0xb4,
		0, 0, 0, 0, 'I', 'E', 'N', 'D', 0xae, 0x42, 0x60, 0x82,
	}
	writeFileForProbe(t, path, raw)
}

func writeTinyText(t *testing.T, path string) {
	t.Helper()
	writeFileForProbe(t, path, []byte("r90 plain text attachment\n"))
}
