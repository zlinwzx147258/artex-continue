package llm

import (
	"strings"
	"testing"
)

// F197 red test: the Responses API nests the failure reason one level down on
// `response.failed` — {"type":"response.failed","response":{"status":"failed",
// "error":{"code":"insufficient_quota","message":"..."}}}. Reading only the
// top-level error made f.Error nil, so the message collapsed to the bare
// "stream error" — no quota marker, no 4xx marker, therefore "transient" to
// every retry classifier, which is how a dead account got replayed on a 750ms
// loop instead of failing over.
func TestParseResponsesFrameFailedCarriesNestedError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		data string
		want []string
	}{
		{
			name: "response.failed with nested code+message",
			data: `{"type":"response.failed","response":{"status":"failed","error":{"code":"insufficient_quota","message":"You exceeded your current quota"}}}`,
			want: []string{"insufficient_quota", "You exceeded your current quota"},
		},
		{
			name: "response.failed with nested message only",
			data: `{"type":"response.failed","response":{"status":"failed","error":{"message":"upstream closed connection"}}}`,
			want: []string{"upstream closed connection"},
		},
		{
			name: "response.failed with nested code only",
			data: `{"type":"response.failed","response":{"status":"failed","error":{"code":"rate_limit_exceeded"}}}`,
			want: []string{"rate_limit_exceeded"},
		},
		{
			name: "top-level error event keeps its code",
			data: `{"type":"error","code":"invalid_api_key","message":"Incorrect API key provided"}`,
			want: []string{"invalid_api_key", "Incorrect API key provided"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, ok, err := parseResponsesFrame("", tc.data)
			if ok {
				t.Fatal("a terminal error event must not map to a StreamEvent")
			}
			if err == nil {
				t.Fatal("expected an error")
			}
			msg := err.Error()
			for _, want := range tc.want {
				if !strings.Contains(msg, want) {
					t.Fatalf("error %q lost %q (the classifier keys on this text)", msg, want)
				}
			}
			// The bare placeholder is what made the failure unrecognizable. It may
			// only remain as a last resort for a genuinely empty event.
			if msg == "openai-responses: stream error" {
				t.Fatalf("error degraded to the bare placeholder: %q", msg)
			}
		})
	}
}

// A response.failed that carries no usable reason at all must still not be the
// bare placeholder — the status is all we have, so surface it.
func TestParseResponsesFrameFailedFallsBackToStatus(t *testing.T) {
	t.Parallel()
	_, ok, err := parseResponsesFrame("response.failed", `{"type":"response.failed","response":{"status":"failed"}}`)
	if ok || err == nil {
		t.Fatal("expected a terminal error")
	}
	if !strings.Contains(err.Error(), "failed") {
		t.Fatalf("error %q dropped the status", err.Error())
	}
}
