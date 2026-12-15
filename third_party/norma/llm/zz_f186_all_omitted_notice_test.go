package llm

import (
	"strings"
	"testing"
)

// F186 — the notice when NO image survives the budget (R144 wording defect).
//
// The generic notice reads "this request already carries N image(s)", which is
// true only when something was kept. When keptCount == 0 every image in the
// request was omitted, so that sentence tells the model the request carries a
// count of zero images — i.e. it reads as a statement about a request that HAS
// images, when in fact nothing visual arrived at all. RED before the fix: the
// 20 MiB case below produced a notice containing "0 image(s)".
func TestF186NoticeWhenNoImageSurvives(t *testing.T) {
	// One 20 MiB image: larger than MaxRequestImageBytes (16 MiB), so the single
	// image in the request is omitted and nothing is kept.
	msgs := []Message{imagesMsg(t, 1, 20<<20)}
	out := BudgetImages(msgs)
	if got := countImages(out); got != 0 {
		t.Fatalf("fixture: a 20 MiB image must be omitted, kept %d", got)
	}
	notice := flattenAllText(out)

	// The defect: the all-omitted notice still claimed a kept-image count.
	if strings.Contains(notice, "already carries 0") || strings.Contains(notice, "0 image(s)") {
		t.Fatalf("all-omitted notice still states a carried image count: %q", notice)
	}
	// The marker other gates and tests key on must survive the rewrite.
	if !strings.Contains(notice, "image not sent") {
		t.Fatalf("all-omitted notice lost the %q marker: %q", "image not sent", notice)
	}
	// And it must say plainly that nothing visual reached the model, so the model
	// cannot assume some other attachment is visible.
	lower := strings.ToLower(notice)
	if !strings.Contains(lower, "no image") {
		t.Fatalf("all-omitted notice must say no image was sent: %q", notice)
	}
	if !strings.Contains(notice, "NOT") {
		t.Fatalf("all-omitted notice must warn the pixels are absent: %q", notice)
	}
	// The budget numbers stay named, so the operator can act on it.
	if !strings.Contains(notice, "16 MiB") {
		t.Fatalf("all-omitted notice must name the byte budget: %q", notice)
	}
}

// F405: The kept-something case must NOT embed volatile keptCount/keptBytes
// (which would mutate historical omitted notices on every later multimodal turn
// and bust the KV prefix cache), while still distinguishing partial omission
// from the all-omitted F186 notice.
func TestF186NoticeWhenSomeImageSurvives(t *testing.T) {
	noticeA := omittedImageNotice(6<<20, 3, 16<<20)
	noticeB := omittedImageNotice(6<<20, 12, 8<<20)
	if noticeA != noticeB {
		t.Fatalf("F405: partial-omission notice must be constant across keptCount/keptBytes:\nA=%q\nB=%q", noticeA, noticeB)
	}
	if !strings.Contains(noticeA, "image not sent") || !strings.Contains(noticeA, "16 MiB") || !strings.Contains(noticeA, "NOT") {
		t.Fatalf("partial-omission notice lost required markers: %q", noticeA)
	}
	if strings.Contains(strings.ToLower(noticeA), "no image") {
		t.Fatalf("partial-omission notice must not claim nothing was sent: %q", noticeA)
	}
}
