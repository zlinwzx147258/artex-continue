package tool

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// TestF188RealCorpusNoFalseKills runs the real image files of the R83 corpus and
// the F181 fixtures through the geometry gate and asserts that no field-producible
// picture became a refusal. It is the standing evidence that reading PNG's IHDR by
// hand agrees with stdlib on everything real, which is the risk this fix carries.
func TestF188RealCorpusNoFalseKills(t *testing.T) {
	var roots []string
	for _, env := range []string{"R83_ASSETS", "F181_ASSETS"} {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			roots = append(roots, v)
		}
	}
	if len(roots) == 0 {
		t.Skip("R83_ASSETS/F181_ASSETS not set; skipping local corpus test")
	}
	mustPass := []string{
		"f.png", "a.png", "b64mod0.png", "b64mod1.png", "b64mod2.png",
		"chunk_after_iend.png", "trailing.png", "xmp_after_iend.png", "pad512.png",
		"exact5MiB.png", "flat4000.png", "flat8000.png", "maxdim_ok.png", "px_exact.png",
		"p1x1.png", "p16.png", "shot1920.png", "shot4096.png", "shot4k.png",
		"thin1x5000.png", "transparent.png", "rgba4000.png", "noise1k.png",
		"f.gif", "multi.gif", "f.jpg", "f.jpeg", "cmyk.jpg", "progressive.jpg",
		"photo2000x1500.jpg", "f.webp", "emoji🎨.png", "trunc.png", "badcrc.png",
	}
	seen := 0
	for _, root := range roots {
		for _, name := range mustPass {
			p := filepath.Join(root, name)
			data, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			seen++
			mt := llm.ImageMediaType(sniffImageMediaType(data))
			if mt == "" {
				continue
			}
			if reason := ImageGeometryError(data); reason != "" {
				// Geometry refusals on real corpus files are only legitimate for
				// the deliberate bombs; anything else is a false kill.
				if !strings.Contains(name, "bomb") && !strings.Contains(name, "px_plus") &&
					!strings.Contains(name, "dimside_plus1") && !strings.Contains(name, "strip") {
					t.Errorf("FALSE KILL: %s refused by the geometry gate: %s", name, reason)
				}
			}
			t.Logf("OK  %-30s %-11s", name, mt)
		}
	}
	if seen == 0 {
		t.Skip("corpus not present")
	}
	t.Logf("checked %d real files", seen)
}
