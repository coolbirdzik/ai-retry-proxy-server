package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// hopByHopHeaders must not be forwarded to/from the upstream.
var hopByHopHeaders = map[string]bool{
	"Connection":          true,
	"Keep-Alive":          true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
	"Te":                  true,
	"Trailers":            true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
}

// Proxy is an http.Handler that:
//  1. Extracts the provider ID from the first URL path segment.
//  2. Forwards the request to the configured upstream (scheme+host of baseURL).
//  3. Retries on configured status codes with exponential back-off.
//
// URL format:  /{provider-id}{upstream-path}
// Example:     /openai/v1/chat/completions
//
// The proxy strips /{provider-id} and sends the remainder to the upstream:
//
//	https://api.openai.com/v1/chat/completions
type Proxy struct {
	cfg    *Config
	client *http.Client
	reqLog *RequestLogger
}

// newProxy creates a Proxy from cfg.
func newProxy(cfg *Config, reqLog *RequestLogger) *Proxy {
	return &Proxy{
		cfg:    cfg,
		reqLog: reqLog,
		client: &http.Client{
			Transport: &http.Transport{
				MaxIdleConns:        200,
				MaxIdleConnsPerHost: 50,
			},
			// Follow redirects transparently (client never sees 3xx).
			// Re-attach auth headers because Go strips them on cross-host redirects.
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return fmt.Errorf("too many redirects (>10)")
				}
				orig := via[0]
				for _, h := range []string{
					"Authorization", "x-api-key", "anthropic-version",
				} {
					if v := orig.Header.Get(h); v != "" {
						req.Header.Set(h, v)
					}
				}
				return nil
			},
		},
	}
}

// ServeHTTP implements http.Handler.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// ── 1. Route: extract /{provider-id} from path ───────────────────────────
	providerID, upstreamPath := splitProviderPath(r.URL.Path)
	if providerID == "" {
		http.Error(w, "path must start with /{provider-id}/...", http.StatusBadRequest)
		return
	}

	provider, ok := p.cfg.Provider[providerID]
	if !ok {
		http.Error(w, fmt.Sprintf("unknown provider %q – check your config", providerID), http.StatusNotFound)
		return
	}

	// ── 2. Buffer request body once (needed for retries) ─────────────────────
	var bodyBytes []byte
	var err error
	if r.Body != nil {
		bodyBytes, err = io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil {
			http.Error(w, "failed to read request body", http.StatusInternalServerError)
			return
		}
	}

	log := slog.With("provider", providerID, "method", r.Method, "path", upstreamPath)

	// Pre-compute upstream URL for logging (same logic as doRequest).
	origin, _ := provider.upstreamOrigin()
	upstreamURL := origin + upstreamPath
	if r.URL.RawQuery != "" {
		upstreamURL += "?" + r.URL.RawQuery
	}

	// Buffer to capture the full response body for logging.
	var logBuf bytes.Buffer

	// ── 3. Retry loop ─────────────────────────────────────────────────────────
	var lastStatus int
	var lastErr error

	for attempt := 0; attempt < p.cfg.Proxy.Retry.MaxAttempts; attempt++ {
		if attempt > 0 {
			delay := p.retryDelay(attempt-1, lastStatus, 0)
			log.Info("retrying",
				"attempt", attempt+1,
				"max", p.cfg.Proxy.Retry.MaxAttempts,
				"delay_ms", delay.Milliseconds(),
				"last_status", lastStatus,
			)
			select {
			case <-r.Context().Done():
				http.Error(w, "client disconnected", http.StatusGatewayTimeout)
				return
			case <-time.After(delay):
			}
		}

		// Log outgoing upstream request.
		if p.reqLog != nil {
			p.reqLog.LogRequest(r.Method, upstreamURL, r.Header, bodyBytes)
		}

		resp, err := p.doRequest(r.Context(), r, providerID, &provider, upstreamPath, bodyBytes)
		if err != nil {
			lastErr = err
			lastStatus = 0
			log.Warn("upstream error", "attempt", attempt+1, "error", err)
			continue
		}

		// Peek at the first 512 bytes of the body so we can check body-match
		// retry patterns. The body is reconstructed so it can still be forwarded
		// if we decide not to retry.
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(snippet), resp.Body))

		if p.shouldRetry(resp.StatusCode) || p.shouldRetryOnBody(snippet) {
			lastStatus = resp.StatusCode
			retryAfterSec := parseRetryAfter(resp.Header.Get("Retry-After"))
			resp.Body.Close() // drain remaining body to allow connection reuse

			log.Warn("retryable response from upstream",
				"status", resp.StatusCode,
				"attempt", attempt+1,
				"body_preview", strings.TrimSpace(string(snippet)),
			)
			lastErr = fmt.Errorf("upstream returned %d", resp.StatusCode)

			// Apply Retry-After delay before the next attempt.
			if attempt+1 < p.cfg.Proxy.Retry.MaxAttempts {
				delay := p.retryDelay(attempt, resp.StatusCode, retryAfterSec)
				select {
				case <-r.Context().Done():
					http.Error(w, "client disconnected", http.StatusGatewayTimeout)
					return
				case <-time.After(delay):
				}
			}
			continue
		}

		// ── 4. Forward successful (or non-retryable) response ────────────────
		log.Info("upstream response",
			"status", resp.StatusCode,
			"attempt", attempt+1,
			"content_type", resp.Header.Get("Content-Type"),
		)
		p.forwardResponse(w, resp, &logBuf)
		if p.reqLog != nil {
			p.reqLog.LogResponse(resp.StatusCode, resp.Header, logBuf.Bytes())
		}
		return
	}

	// All attempts exhausted.
	log.Error("all retries exhausted",
		"attempts", p.cfg.Proxy.Retry.MaxAttempts,
		"last_status", lastStatus,
		"last_error", lastErr,
	)
	http.Error(w,
		fmt.Sprintf("upstream unavailable after %d attempt(s): %v",
			p.cfg.Proxy.Retry.MaxAttempts, lastErr),
		http.StatusBadGateway,
	)
}

// splitProviderPath splits a path of the form "/{provider-id}{rest}" into its
// two components.  rest always starts with "/" (or is "/" when nothing follows).
//
//	"/openai/v1/chat/completions" → ("openai", "/v1/chat/completions")
//	"/anthropic/v1/messages"      → ("anthropic", "/v1/messages")
//	"/openai"                     → ("openai", "/")
//	"/"                           → ("", "/")
func splitProviderPath(path string) (providerID, rest string) {
	trimmed := strings.TrimPrefix(path, "/")
	if trimmed == "" {
		return "", "/"
	}
	idx := strings.IndexByte(trimmed, '/')
	if idx == -1 {
		return trimmed, "/"
	}
	return trimmed[:idx], trimmed[idx:]
}

// shouldRetry returns true if statusCode is in the configured retry list.
func (p *Proxy) shouldRetry(code int) bool {
	for _, c := range p.cfg.Proxy.Retry.RetryOn {
		if code == c {
			return true
		}
	}
	return false
}

// shouldRetryOnBody returns true if the response body snippet contains any of
// the configured retry_on_body substrings.
func (p *Proxy) shouldRetryOnBody(snippet []byte) bool {
	if len(snippet) == 0 {
		return false
	}
	s := string(snippet)
	for _, pattern := range p.cfg.Proxy.Retry.RetryOnBody {
		if pattern != "" && strings.Contains(s, pattern) {
			return true
		}
	}
	return false
}

// retryDelay computes the sleep duration before the next attempt.
// attempt is 0-based (0 = before first retry).
// If retryAfterSec > 0 and the last status was 429, that value takes priority.
func (p *Proxy) retryDelay(attempt, status int, retryAfterSec float64) time.Duration {
	if status == 429 && retryAfterSec > 0 {
		return time.Duration(retryAfterSec * float64(time.Second))
	}
	delay := float64(p.cfg.Proxy.Retry.parsedInitialDelay())
	for i := 0; i < attempt; i++ {
		delay *= p.cfg.Proxy.Retry.Multiplier
	}
	if max := float64(p.cfg.Proxy.Retry.parsedMaxDelay()); delay > max {
		delay = max
	}
	if p.cfg.Proxy.Retry.Jitter {
		delay *= 0.5 + rand.Float64()*0.5
	}
	return time.Duration(delay)
}

// doRequest constructs and executes an HTTP request to the upstream.
//
// Upstream URL:  {scheme}://{host-from-baseURL}{upstreamPath}[?query]
// The path component of baseURL is intentionally ignored; the client provides
// the full path (after the provider prefix is stripped).
func (p *Proxy) doRequest(
	ctx context.Context,
	orig *http.Request,
	providerID string,
	provider *ProviderConfig,
	upstreamPath string,
	body []byte,
) (*http.Response, error) {
	origin, _ := provider.upstreamOrigin() // already validated at startup

	upstreamURL := origin + upstreamPath
	if orig.URL.RawQuery != "" {
		upstreamURL += "?" + orig.URL.RawQuery
	}

	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}

	req, err := http.NewRequestWithContext(ctx, orig.Method, upstreamURL, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}

	// Copy non-hop-by-hop headers from the original request.
	for key, values := range orig.Header {
		if hopByHopHeaders[http.CanonicalHeaderKey(key)] {
			continue
		}
		for _, v := range values {
			req.Header.Add(key, v)
		}
	}

	// Inject API key from config (overrides whatever the client sent).
	if provider.Options.APIKey != "" {
		switch provider.upstreamType(providerID) {
		case "anthropic":
			req.Header.Set("x-api-key", provider.Options.APIKey)
			if req.Header.Get("anthropic-version") == "" {
				req.Header.Set("anthropic-version", "2023-06-01")
			}
		default: // openai-compatible
			req.Header.Set("Authorization", "Bearer "+provider.Options.APIKey)
		}
	}

	// Inject extra static headers defined in config.
	for k, v := range provider.Options.Headers {
		req.Header.Set(k, v)
	}

	if len(body) > 0 {
		req.ContentLength = int64(len(body))
	}

	return p.client.Do(req)
}

// forwardResponse streams the upstream response back to the client.
// For SSE (text/event-stream), each chunk is flushed immediately.
// If captureBuf is non-nil, the full response body is tee'd into it for logging.
func (p *Proxy) forwardResponse(w http.ResponseWriter, resp *http.Response, captureBuf *bytes.Buffer) {
	defer resp.Body.Close()

	for key, values := range resp.Header {
		if hopByHopHeaders[http.CanonicalHeaderKey(key)] {
			continue
		}
		for _, v := range values {
			w.Header().Add(key, v)
		}
	}
	w.WriteHeader(resp.StatusCode)

	var bodyReader io.Reader = resp.Body
	if captureBuf != nil {
		bodyReader = io.TeeReader(resp.Body, captureBuf)
	}

	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		flusher, canFlush := w.(http.Flusher)
		buf := make([]byte, 4096)
		for {
			n, readErr := bodyReader.Read(buf)
			if n > 0 {
				if _, writeErr := w.Write(buf[:n]); writeErr != nil {
					return
				}
				if canFlush {
					flusher.Flush()
				}
			}
			if readErr != nil {
				return
			}
		}
	} else {
		io.Copy(w, bodyReader) //nolint:errcheck
	}
}

// parseRetryAfter parses the Retry-After header value (seconds integer or
// HTTP-date) and returns the number of seconds to wait.  Returns 0 on failure.
func parseRetryAfter(value string) float64 {
	if value == "" {
		return 0
	}
	if sec, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil {
		return sec
	}
	if t, err := http.ParseTime(value); err == nil {
		if rem := time.Until(t).Seconds(); rem > 0 {
			return rem
		}
	}
	return 0
}
