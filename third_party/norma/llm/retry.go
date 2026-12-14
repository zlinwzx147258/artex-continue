package llm

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// slowAttemptLog is the elapsed time above which even a SUCCESSFUL establishment
// attempt is logged. 5s is well above a healthy connect+headers exchange on a
// local/LAN gateway, so a normal request logs nothing at all.
const slowAttemptLog = 5 * time.Second

// redactURL strips any userinfo from a request URL before it reaches the log. The
// LLM endpoint is operator-configured and an http(s):// proxy-style base URL may
// legitimately carry user:pass@, so logging the raw URL would write credentials
// into the log. Query strings are dropped for the same reason (some gateways take
// a key as a query parameter).
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(unparseable url)"
	}
	u.User = nil
	u.RawQuery = ""
	return u.String()
}

// errOrStatus renders whichever of the two describes this attempt: the transport
// error when client.Do failed, else the HTTP status that made it non-200.
func errOrStatus(err error, resp *http.Response) string {
	if err != nil {
		return err.Error()
	}
	if resp == nil {
		return "no response"
	}
	return "status " + itoa(resp.StatusCode)
}

// itoa is strconv.Itoa without the import, kept local because this file's only
// numeric formatting need is the status code above.
func itoa(n int) string { return fmt.Sprintf("%d", n) }

// doStream sends the streaming request with retries on transient failures and
// returns a 200 response (caller reads + closes the body). Only the request
// establishment phase is retried — connection reset / timeout / 429 / 5xx before
// any stream data is consumed — so retrying is safe (it can't duplicate
// partially-streamed assistant output). A mid-stream drop is the caller's to
// surface. Context cancellation is never retried and interrupts the backoff.
// Count comes from cfg.retries(), the wait between attempts from
// cfg.retryDelay() (exponential by default, fixed when Config.RetryInterval is set).
func doStream(ctx context.Context, cfg Config, url string, body []byte, setHeaders func(*http.Request), errPrefix string) (*http.Response, error) {
	// Rate limit once per logical request (outside the retry loop, so retries do
	// not consume additional tokens). Shared across all callers of this provider.
	if err := cfg.limiter.Wait(ctx); err != nil {
		return nil, err
	}
	retries := cfg.retries()
	for attempt := 0; ; attempt++ {
		start := time.Now() // F222: per-attempt elapsed time, for the retry log
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		setHeaders(req)

		// Resolved per attempt: a caller-supplied client is validated by the
		// compiler, but a Config.Proxy only fails here (see httpClient).
		client, cerr := httpClient(cfg)
		if cerr != nil {
			return nil, cerr
		}
		resp, err := client.Do(req)
		if err == nil && resp.StatusCode == http.StatusOK {
			// F222: an attempt that SUCCEEDED but took a long time is the other half
			// of the blind spot — a slow dial that eventually connects leaves no
			// trace either, so "the call was 40s" had no explanation in the log.
			if el := time.Since(start); el >= slowAttemptLog {
				log.Printf("[llm] attempt %d/%d ok after %v (url=%s)", attempt+1, retries+1, el.Round(time.Millisecond), redactURL(url))
			}
			return resp, nil
		}
		// Also logged when the call's own budget fired (ctx.Err() != nil): a
		// cancelled attempt is precisely the event an operator needs to see, and
		// it may have been cut well below slowAttemptLog.
		if el := time.Since(start); el >= slowAttemptLog || attempt > 0 || ctx.Err() != nil {
			// The 9-minute blank in production (23:54:31 → 00:02:22) was this loop
			// grinding with zero output: 20 dials of 30s each, each one silent.
			log.Printf("[llm] attempt %d/%d failed after %v: %v (url=%s)", attempt+1, retries+1, el.Round(time.Millisecond), errOrStatus(err, resp), redactURL(url))
		}

		retryable := false
		switch {
		case err != nil:
			retryable = ctx.Err() == nil // transient network error (not cancellation)
		case isRetryableStatus(resp.StatusCode):
			retryable = true
		}
		// F251/R310: report this failed attempt to the retry gate (see retry_gate.go).
		// The host that owns the circuit-breaker state counts it and decides whether
		// another attempt is worthwhile; once it says no, the remaining budget is
		// dropped instead of being spent on an endpoint already proven dead.
		// Production measured the cost of not doing this: 21 attempts × ~20.4s ≈
		// 428s per logical request during a 502 storm.
		//
		// Dropping retryable (rather than returning here) deliberately routes the
		// failure through the terminal branch below, which reads the bounded error
		// body and formats the same "<prefix>: status N: <reason>" message the
		// caller's own classifier already understands (quota / forbidden / 4xx).
		if retryable && !retryAllowed(ctx, errOrStatus(err, resp)) {
			log.Printf("[llm] attempt %d/%d stopped by circuit gate after %v: %v (url=%s)",
				attempt+1, retries+1, time.Since(start).Round(time.Millisecond), errOrStatus(err, resp), redactURL(url))
			retryable = false
		}
		if attempt >= retries || !retryable {
			if err != nil {
				return nil, err
			}
			// The body is read only to describe the failure, so bound it: this is
			// the path F122 measured at ~170 MiB allocated for a 32 MiB response,
			// and any gateway returning a retryable non-429 status reaches it.
			// Truncate rather than fail closed: the caller (and its own retry/quota
			// classification) still needs the status and the start of the message.
			data, truncated := readBoundedPrefix(resp, maxErrorBodyBytes)
			resp.Body.Close()
			reason := strings.TrimSpace(string(data))
			if truncated {
				reason += fmt.Sprintf(" [truncated at %d bytes]", maxErrorBodyBytes)
			}
			return nil, fmt.Errorf("%s: status %d: %s", errPrefix, resp.StatusCode, reason)
		}
		if resp != nil {
			resp.Body.Close()
		}
		if !backoffSleep(ctx, cfg.retryDelay(attempt)) {
			return nil, ctx.Err() // context cancelled during backoff
		}
	}
}

// httpClient returns the client to send with. NewProvider fills a nil
// Config.HTTPClient in, but doStream is also reachable with a hand-built Config
// (and a provider whose Config was copied before that fill-in), where calling
// through a nil *http.Client panics inside net/http. Building a client from
// Config.Proxy keeps the request working instead of taking the process down; a
// caller that wants its own transport still just sets one.
//
// A Config.Proxy that cannot be turned into a transport is returned to the
// caller as an error rather than papered over. Silently sending through
// http.DefaultClient instead would egress directly, bypassing the proxy the
// operator configured — and the reason to configure one is usually that the
// direct route does not work, so the request would ride a path the operator
// deliberately excluded (F146; R75). This is also the behavior the layers above
// already assume: a proxy that cannot be parsed fails provider construction
// (NewProvider) and rejects the LLM profile, so a caller reaching here with one
// gets an error instead of a quiet downgrade.
func httpClient(cfg Config) (*http.Client, error) {
	if cfg.HTTPClient != nil {
		return cfg.HTTPClient, nil
	}
	return defaultHTTPClient(cfg.Proxy)
}

func isRetryableStatus(code int) bool {
	switch code {
	case http.StatusRequestTimeout, // 408
		http.StatusTooManyRequests,     // 429
		http.StatusInternalServerError, // 500
		http.StatusBadGateway,          // 502
		http.StatusServiceUnavailable,  // 503
		http.StatusGatewayTimeout:      // 504
		return true
	}
	return false
}

// expBackoff is the default retry ladder: 0.5s, 1s, 2s, … capped at 8s. Used
// whenever the caller did not pin a fixed interval on the Config.
//
// F211/R193: the attempt is clamped BEFORE the shift. 500ms<<34 is already 2386092h
// and 500ms<<35 has overflowed to a NEGATIVE duration; the `d > 8*time.Second` cap
// below does not catch that, because a negative d is not > 8s — so the caller got a
// negative wait, backoffSleep returned immediately (d <= 0), and the retry ladder
// degenerated into a tight replay loop against a provider that had just asked for
// less traffic. Silent, not a panic. Clamping at 5 keeps every observable value
// identical (500ms<<5 = 16s already exceeds the 8s cap) while making the negative
// and zero branches unreachable; the same clamp shape as server's
// concurrencyLimitBackoff (F204/R179).
func expBackoff(attempt int) time.Duration {
	if attempt > 5 {
		attempt = 5
	}
	d := 500 * time.Millisecond * (1 << attempt)
	if d > 8*time.Second {
		d = 8 * time.Second
	}
	return d
}

// backoffSleep waits d, interruptible by ctx. Returns false if the context was
// cancelled (or d is non-positive, which never happens for a real wait).
func backoffSleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
