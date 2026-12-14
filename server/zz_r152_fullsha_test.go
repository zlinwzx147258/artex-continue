package server

// R152: goal-3 final acceptance. The R147 probes report sha256[:16]; the task
// requires bit-for-bit equality, so this probe reports the FULL 64 hex chars of
// both the file on disk and the blob the fake upstream received, and fails on
// any difference. Additive test only — no product code is touched. Upstreams are
// httptest; no real model is contacted.

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/norma/llm"
)

func r152FullBlobs(t *testing.T, body []byte) []string {
	t.Helper()
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return nil
	}
	var out []string
	var walk func(any)
	walk = func(x any) {
		switch n := x.(type) {
		case map[string]any:
			for _, c := range n {
				walk(c)
			}
		case []any:
			for _, c := range n {
				walk(c)
			}
		case string:
			s := n
			if i := strings.Index(s, ";base64,"); i >= 0 {
				s = s[i+len(";base64,"):]
			}
			if len(s) < 32 {
				return
			}
			raw, err := base64.StdEncoding.DecodeString(s)
			if err != nil || r90Magic(raw) == "" {
				return
			}
			sum := sha256.Sum256(raw)
			out = append(out, hex.EncodeToString(sum[:]))
		}
	}
	walk(v)
	return out
}

// TestR152S1FullSHA proves the two blobs the upstream receives are byte-identical
// to the uploaded files by comparing all 64 hex chars of the digest.
func TestR152S1FullSHA(t *testing.T) {
	r147Assets(t)
	f := r90NewFixture(t, llm.FormatAnthropic)
	assets := r90Assets(t)
	pngB, err := os.ReadFile(filepath.Join(assets, "f.png"))
	if err != nil {
		t.Skip(err)
	}
	jpgB, err := os.ReadFile(filepath.Join(assets, "f.jpeg"))
	if err != nil {
		t.Skip(err)
	}
	src := map[string][]byte{"a.png": pngB, "b.jpg": jpgB}
	atts := r147Upload(t, f, []string{"a.png", "b.jpg"}, src)
	if len(atts) != 2 {
		t.Fatalf("want 2 attachments, got %d", len(atts))
	}

	up, srv := r147StartUp(t, llm.FormatAnthropic, []string{"uploads/a.png", "uploads/b.jpg"})
	prov, err := (agent.Config{Format: llm.FormatAnthropic, BaseURL: srv.URL, APIKey: "fake-key",
		Model: "fake-vision", Stream: false}).NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	f.s.chatAgent = agent.NewChatAgent(prov, "fake-vision", f.dir, r90TranscriptStore(t, f), 200000)
	f.s.chatAgent.SetNonStreaming(func() bool { return true })
	f.r90Send(t, "帮我看看这两张图", atts)

	sess := filepath.Join(f.dir, "sessions", convSessionID(f.conv.ID))
	disk := func(name string) string {
		b, err := os.ReadFile(filepath.Join(sess, "uploads", name))
		if err != nil {
			t.Fatalf("read uploaded %s: %v", name, err)
		}
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	wantFull := []string{disk("a.png"), disk("b.jpg")}
	got := r152FullBlobs(t, up.at(up.n()-1))

	t.Logf("R152 S1 disk  a.png = %s (%d B)", wantFull[0], len(pngB))
	t.Logf("R152 S1 disk  b.jpg = %s (%d B)", wantFull[1], len(jpgB))
	for _, g := range got {
		t.Logf("R152 S1 wire  blob  = %s", g)
	}

	seen := map[string]bool{}
	for _, g := range got {
		seen[g] = true
	}
	hit := 0
	for _, w := range wantFull {
		if seen[w] {
			hit++
		}
	}
	t.Logf("R152 S1 FULL-SHA bit-identical = %d/2 (blobs on wire = %d)", hit, len(got))
	if hit != 2 || len(got) != 2 {
		t.Fatalf("FULL sha256 mismatch: %d/2, wire=%v want=%v", hit, got, wantFull)
	}
}

// TestR152S2AllFourFormats drives GIF and WEBP — the two whitelisted formats R147
// never exercised end to end — through the same user path, and reports the media
// type each one arrives as on the wire, so the support table rests on evidence
// rather than on the whitelist alone.
func TestR152S2AllFourFormats(t *testing.T) {
	r147Assets(t)
	assets := r90Assets(t)
	cases := []struct{ file, media string }{
		{"f.png", "image/png"},
		{"f.jpeg", "image/jpeg"},
		{"f.gif", "image/gif"},
		{"f.webp", "image/webp"},
	}
	for _, c := range cases {
		c := c
		t.Run(c.file, func(t *testing.T) {
			f := r90NewFixture(t, llm.FormatAnthropic)
			b, err := os.ReadFile(filepath.Join(assets, c.file))
			if err != nil {
				t.Skip(err)
			}
			dst := "u_" + c.file
			atts := r147Upload(t, f, []string{dst}, map[string][]byte{dst: b})
			if len(atts) != 1 {
				t.Fatalf("want 1 attachment, got %d", len(atts))
			}
			up, srv := r147StartUp(t, llm.FormatAnthropic, []string{"uploads/" + dst})
			prov, err := (agent.Config{Format: llm.FormatAnthropic, BaseURL: srv.URL, APIKey: "fake-key",
				Model: "fake-vision", Stream: false}).NewProvider()
			if err != nil {
				t.Fatal(err)
			}
			f.s.chatAgent = agent.NewChatAgent(prov, "fake-vision", f.dir, r90TranscriptStore(t, f), 200000)
			f.s.chatAgent.SetNonStreaming(func() bool { return true })
			f.r90Send(t, "看图", atts)

			sess := filepath.Join(f.dir, "sessions", convSessionID(f.conv.ID))
			disk, err := os.ReadFile(filepath.Join(sess, "uploads", dst))
			if err != nil {
				t.Fatalf("read upload: %v", err)
			}
			want := sha256.Sum256(disk)
			wire := up.at(up.n() - 1)
			got := r152FullBlobs(t, wire)
			ok := len(got) == 1 && got[0] == hex.EncodeToString(want[:])
			// The declared media type the adapter serialized for this block.
			declared := strings.Contains(string(wire), c.media)
			t.Logf("R152 S2 %-8s media=%s declared=%v blobs=%d full-sha-match=%v",
				c.file, c.media, declared, len(got), ok)
			if !ok {
				t.Fatalf("%s did not reach upstream byte-identically: %v", c.file, got)
			}
			if !declared {
				t.Errorf("%s sent, but not declared as %s", c.file, c.media)
			}
		})
	}
}