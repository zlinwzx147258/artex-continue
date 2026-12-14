package llm

// F196/R155 — the LLM provider's egress guard.
//
// R155 measured POST /v1/messages and POST /chat/completions reaching a local
// listener with accept=1. The built-in client now carries safedial's guard.
//
// The default posture deliberately keeps loopback OPEN here: a local model gateway
// (ollama / vLLM / an in-house gateway) and the deployment's own default profile
// (http://127.0.0.1:8787/api/v1) are loopback, and refusing them by default would
// take a working installation offline. The red arm therefore uses the strict
// posture, and the metadata arm shows the segment that is refused in every posture.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/safedial"
)

// f196LLMServer is a tiny OpenAI-format endpoint that records hits.
func f196LLMServer(t *testing.T, hits *int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits++
		t.Logf("LOCAL LLM LISTENER ACCEPTED: %s %s", r.Method, r.URL.Path)
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{"id":"1","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestF196LLMStrictRefusesLoopbackBaseURL — R155's POST /chat/completions shape,
// refused by the guard under the strict posture.
func TestF196LLMStrictRefusesLoopbackBaseURL(t *testing.T) {
	t.Setenv(safedial.AllowSensitiveEnv, "")
	t.Setenv(safedial.StrictEnv, "1")
	var hits int
	srv := f196LLMServer(t, &hits)

	p, err := NewProvider(Config{Format: FormatOpenAI, BaseURL: srv.URL, APIKey: "x", Model: "m",
		MaxRetries: -1})
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	_, _, _, cerr := p.Complete(context.Background(), CompletionRequest{
		Messages: []Message{UserText("hi")},
	})
	if cerr == nil {
		t.Fatalf("provider reached loopback under the strict posture (hits=%d)", hits)
	}
	if hits != 0 {
		t.Errorf("listener accepted %d request(s)", hits)
	}
	if !strings.Contains(cerr.Error(), "safedial:") {
		t.Fatalf("refused, but not by the guard: %v", cerr)
	}
}

// TestF196LLMDefaultPostureKeepsLocalGateway — the accept control: a local model
// gateway must keep working, because that is what the deployment actually runs.
func TestF196LLMDefaultPostureKeepsLocalGateway(t *testing.T) {
	t.Setenv(safedial.AllowSensitiveEnv, "")
	t.Setenv(safedial.StrictEnv, "")
	var hits int
	srv := f196LLMServer(t, &hits)
	p, err := NewProvider(Config{Format: FormatOpenAI, BaseURL: srv.URL, APIKey: "x", Model: "m",
		MaxRetries: -1})
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	if _, _, _, cerr := p.Complete(context.Background(), CompletionRequest{
		Messages: []Message{UserText("hi")},
	}); cerr != nil {
		t.Fatalf("default posture broke a local model gateway (%v); the live deployment's "+
			"default profile is 127.0.0.1", cerr)
	}
	if hits == 0 {
		t.Fatal("request never reached the local server")
	}
}

// TestF196LLMRefusesMetadataBaseURL — refused in the default posture too, which is
// the case that matters: a base URL is the field an attacker would repoint.
func TestF196LLMRefusesMetadataBaseURL(t *testing.T) {
	t.Setenv(safedial.AllowSensitiveEnv, "")
	t.Setenv(safedial.StrictEnv, "")
	for _, format := range []Format{FormatOpenAI, FormatAnthropic, FormatOpenAIResponses} {
		p, err := NewProvider(Config{Format: format, BaseURL: "http://169.254.169.254/v1",
			APIKey: "x", Model: "m", MaxRetries: -1})
		if err != nil {
			t.Fatalf("%s provider: %v", format, err)
		}
		_, _, _, cerr := p.Complete(context.Background(), CompletionRequest{
			Messages: []Message{UserText("hi")},
		})
		if cerr == nil {
			t.Fatalf("%s reached the metadata address", format)
		}
		if !strings.Contains(cerr.Error(), "safedial:") {
			t.Fatalf("%s refused, but not by the guard: %v", format, cerr)
		}
	}
}
