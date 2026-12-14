package server

import (
	"net/url"
	"strconv"
	"testing"
)

// TestF70PageCap pins the OFFSET bound added for R34 §6.2/§6.3: page*size must never
// exceed listMaxOffset, while every value the UI can actually ask for is untouched.
func TestF70PageCap(t *testing.T) {
	cases := []struct {
		name     string
		q        string
		wantPage int
		wantSize int
	}{
		{"default", "", 0, listDefaultPageSize},
		{"normal page 3", "page=3&size=50", 3, 50},
		{"ui max size 100", "page=5&size=100", 5, 100},
		{"huge page clamped", "page=1000000&size=50", listMaxOffset / 50, 50},
		{"huge page size100", "page=1000000&size=100", listMaxOffset / 100, 100},
		{"huge page size1", "page=1000000&size=1", listMaxOffset, 1},
		{"absurd page", "page=2147483647&size=1000", listMaxOffset / 1000, 1000},
		{"negative page", "page=-5&size=50", 0, 50},
		{"size over max falls back", "page=1000000&size=99999", listMaxOffset / listDefaultPageSize, listDefaultPageSize},
		{"size zero falls back", "page=10&size=0", 10, listDefaultPageSize},
		{"non-numeric page", "page=abc&size=50", 0, 50},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q, err := url.ParseQuery(tc.q)
			if err != nil {
				t.Fatal(err)
			}
			page, size := listPageParams(q)
			if page != tc.wantPage || size != tc.wantSize {
				t.Fatalf("q=%q got page=%d size=%d, want page=%d size=%d", tc.q, page, size, tc.wantPage, tc.wantSize)
			}
			if size <= 0 {
				t.Fatalf("size must stay positive, got %d", size)
			}
			if off := page * size; off > listMaxOffset {
				t.Fatalf("offset %d exceeds listMaxOffset %d (q=%q)", off, listMaxOffset, tc.q)
			}
		})
	}
	// The bound must not be reachable by ordinary navigation: 100k offset at the
	// largest selectable page size is still ~2000 clicks away.
	if clicks := listMaxOffset / (listMaxPageSize); clicks < 100 {
		t.Fatalf("cap too tight: only %d pages at max size", clicks)
	}
	t.Logf("listMaxOffset=%d (%s pages at size=%d, %s at size=%d)",
		listMaxOffset, strconv.Itoa(listMaxOffset/listMaxPageSize), listMaxPageSize,
		strconv.Itoa(listMaxOffset/listDefaultPageSize), listDefaultPageSize)
}
