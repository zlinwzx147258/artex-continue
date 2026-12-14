package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// TestF122RealGatewayOversize429 drives the whole shipped path over a real TCP
// socket: Config.NewProvider -> quotaAwareHTTPClient -> quotaAwareTransport ->
// norma's Stream retry loop. The stub gateway answers every 429 with an
// unbounded body, which is exactly the F116 trigger. The pre-fix code would
// io.ReadAll that body on each of the 4 retry attempts; the assertion is that
// the call still terminates with a correct, quota-classified error while the
// memory handed to the allocator stays bounded.
func TestF122RealGatewayOversize429(t *testing.T) {
	const chunk = 1 << 20 // 1 MiB per write
	var written int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		// 32 MiB of quota-signalling body, then EOF. Streamed so the server
		// itself does not need a 32 MiB buffer.
		blob := []byte(`{"error":{"code":"insufficient_quota","message":"You exceeded your current quota.` +
			strings.Repeat("x", chunk-90) + `"}}`)
		for i := 0; i < 32; i++ {
			if _, err := w.Write(blob); err != nil {
				return
			}
			written += int64(len(blob))
		}
	}))
	defer upstream.Close()

	prov, err := ConfigFrom("openai", "test-model", upstream.URL, "test-key", "").NewProvider()
	if err != nil {
		t.Fatal(err)
	}

	before := totalAlloc()
	var streamErr error
	for _, err := range prov.Stream(context.Background(), llm.CompletionRequest{
		Messages: []llm.Message{llm.UserText("ping")},
	}) {
		if err != nil {
			streamErr = err
		}
	}
	alloc := int64(totalAlloc() - before)

	// norma embeds the (now clipped) response body in its error string, so never
	// log the raw error here — it would dump up to the cap into the test log.
	classified := streamErr != nil && IsQuotaExhaustedMessage(streamErr.Error())
	t.Logf("F122 real-gateway: stub served %d MiB of 429 body | call allocated %d MiB | err=%v | quota-classified=%v",
		written>>20, alloc>>20, streamErr != nil, classified)

	if streamErr == nil {
		t.Fatal("expected an error from an always-429 gateway")
	}
	// Behaviour preserved end-to-end: the quota signal was still recognized, so
	// the transport's 402 normalization reached norma's retry/error path.
	if !classified {
		t.Fatal("quota signal lost through the real path (classification failed)")
	}
	// 4 attempts (1 + 3 retries) x 32 MiB would be ~128 MiB unbounded.
	if alloc >= int64(16<<20) {
		t.Fatalf("allocated %d bytes for a %d-byte hostile body; the cap is not effective end-to-end", alloc, written)
	}
}

// TestF122Normal429StillWorksOverSocket is the green half of the no-regression
// pair: an ordinary small 429 keeps its exact body and status through the real
// client, so the cap changes nothing for well-behaved gateways.
func TestF122Normal429StillWorksOverSocket(t *testing.T) {
	t.Parallel()
	const body = `{"error":{"message":"slow down","type":"rate_limit_exceeded"}}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, body)
	}))
	defer upstream.Close()

	client, err := quotaAwareHTTPClient("", "")
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, upstream.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	// Ordinary rate limiting must NOT be normalized to 402.
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status=%d, want 429", resp.StatusCode)
	}
	if string(got) != body {
		t.Fatalf("body=%q, want byte-identical %q", got, body)
	}
}
