package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// Config mirrors OpenCode's provider config format, with an extra "proxy" section
// for server-specific settings (listen address, retry policy, etc.).
//
// The "provider" section is identical to what you'd put in opencode.json,
// so you can share / reuse the same file.
type Config struct {
	Provider map[string]ProviderConfig `json:"provider"`
	Proxy    ProxySettings             `json:"proxy"`
}

// ProviderConfig matches OpenCode's per-provider config shape.
type ProviderConfig struct {
	// Npm is the AI-SDK package name, e.g. "@ai-sdk/anthropic".
	// Used to detect whether Anthropic-style auth headers should be injected.
	Npm string `json:"npm"`

	// Name is a human-readable display name (optional, informational only).
	Name string `json:"name"`

	// Options holds SDK-level options; the proxy uses baseURL and apiKey.
	Options ProviderOptions `json:"options"`

	// Models is ignored by the proxy but parsed so the file can be shared
	// verbatim with OpenCode.
	Models map[string]json.RawMessage `json:"models"`
}

// ProviderOptions mirrors OpenCode's provider options object.
type ProviderOptions struct {
	// BaseURL of the upstream, e.g. "https://api.openai.com/v1".
	// The proxy extracts scheme+host to build upstream URLs, so the path
	// component here determines what path prefix the proxy expects from clients.
	BaseURL string `json:"baseURL"`

	// APIKey to inject into outgoing requests.
	// Supports ${ENV_VAR} expansion (applied at load time by os.ExpandEnv).
	// If empty, the client's own Authorization / x-api-key header is forwarded.
	APIKey string `json:"apiKey"`

	// Headers are extra HTTP headers to add to every upstream request.
	Headers map[string]string `json:"headers"`
}

// upstreamType returns "anthropic" when the provider uses Anthropic's auth
// convention (x-api-key header), and "openai" otherwise.
func (pc *ProviderConfig) upstreamType(providerID string) string {
	if strings.Contains(strings.ToLower(pc.Npm), "anthropic") {
		return "anthropic"
	}
	if strings.ToLower(providerID) == "anthropic" {
		return "anthropic"
	}
	return "openai"
}

// upstreamOrigin returns "scheme://host" extracted from options.baseURL.
// The proxy forwards requests to this origin, appending the request path
// after stripping the /{provider-id} prefix.
//
// Example: baseURL "https://api.openai.com/v1" → "https://api.openai.com"
func (pc *ProviderConfig) upstreamOrigin() (string, error) {
	if pc.Options.BaseURL == "" {
		return "", fmt.Errorf("options.baseURL is required")
	}
	u, err := url.Parse(pc.Options.BaseURL)
	if err != nil {
		return "", fmt.Errorf("invalid options.baseURL %q: %w", pc.Options.BaseURL, err)
	}
	if u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("options.baseURL %q must include scheme and host", pc.Options.BaseURL)
	}
	return u.Scheme + "://" + u.Host, nil
}

// ProxySettings holds proxy-specific configuration (not part of OpenCode format).
type ProxySettings struct {
	// Listen address, e.g. ":8080".
	Listen string `json:"listen"`

	// LogLevel: debug | info | warn | error.
	LogLevel string `json:"log_level"`

	Retry RetryConfig `json:"retry"`
}

// RetryConfig controls retry behaviour for upstream errors.
type RetryConfig struct {
	// MaxAttempts is the total number of tries (1 = no retry).
	MaxAttempts int `json:"max_attempts"`

	// InitialDelay before the first retry, e.g. "500ms".
	InitialDelay string `json:"initial_delay"`

	// MaxDelay caps the exponential backoff, e.g. "30s".
	MaxDelay string `json:"max_delay"`

	// Multiplier for exponential backoff (e.g. 2.0 doubles each attempt).
	Multiplier float64 `json:"multiplier"`

	// Jitter adds ±50 % randomness to reduce thundering-herd effects.
	Jitter bool `json:"jitter"`

	// RetryOn is the list of HTTP status codes that trigger a retry.
	RetryOn []int `json:"retry_on"`

	// RetryOnBody is a list of substrings; if the upstream response body contains
	// any of them the request is retried regardless of status code.
	// Example: ["No compatible Claude accounts available"]
	RetryOnBody []string `json:"retry_on_body"`
}

func (rc *RetryConfig) parsedInitialDelay() time.Duration {
	d, err := time.ParseDuration(rc.InitialDelay)
	if err != nil {
		return 500 * time.Millisecond
	}
	return d
}

func (rc *RetryConfig) parsedMaxDelay() time.Duration {
	d, err := time.ParseDuration(rc.MaxDelay)
	if err != nil {
		return 30 * time.Second
	}
	return d
}

// loadConfig reads the JSON/JSONC file at path, expands ${ENV} variables,
// strips comments, and returns a validated Config.
func loadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}

	// Expand environment variables before stripping comments so that
	// values like "${OPENAI_API_KEY}" are resolved first.
	expanded := os.ExpandEnv(string(raw))

	cleaned := removeTrailingCommas(stripJSONCComments([]byte(expanded)))

	var cfg Config
	if err := json.Unmarshal(cleaned, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	// Apply defaults to proxy settings.
	if cfg.Proxy.Listen == "" {
		cfg.Proxy.Listen = ":8080"
	}
	if cfg.Proxy.LogLevel == "" {
		cfg.Proxy.LogLevel = "info"
	}
	r := &cfg.Proxy.Retry
	if r.MaxAttempts <= 0 {
		r.MaxAttempts = 3
	}
	if r.InitialDelay == "" {
		r.InitialDelay = "500ms"
	}
	if r.MaxDelay == "" {
		r.MaxDelay = "30s"
	}
	if r.Multiplier <= 0 {
		r.Multiplier = 2.0
	}
	if len(r.RetryOn) == 0 {
		r.RetryOn = []int{429, 500, 502, 503, 504}
	}

	// Validate each provider.
	for id, p := range cfg.Provider {
		if _, err := p.upstreamOrigin(); err != nil {
			return nil, fmt.Errorf("provider %q: %w", id, err)
		}
	}

	return &cfg, nil
}

// stripJSONCComments removes // and /* */ comments from a JSON byte slice
// without touching content inside string literals.
func stripJSONCComments(data []byte) []byte {
	out := make([]byte, 0, len(data))
	i := 0
	for i < len(data) {
		ch := data[i]

		// String literal – copy verbatim, respecting escape sequences.
		if ch == '"' {
			out = append(out, ch)
			i++
			for i < len(data) {
				c := data[i]
				if c == '\\' && i+1 < len(data) {
					out = append(out, c, data[i+1])
					i += 2
					continue
				}
				out = append(out, c)
				i++
				if c == '"' {
					break
				}
			}
			continue
		}

		// Single-line comment: // …
		if ch == '/' && i+1 < len(data) && data[i+1] == '/' {
			for i < len(data) && data[i] != '\n' {
				i++
			}
			continue
		}

		// Multi-line comment: /* … */
		if ch == '/' && i+1 < len(data) && data[i+1] == '*' {
			i += 2
			for i+1 < len(data) {
				if data[i] == '*' && data[i+1] == '/' {
					i += 2
					break
				}
				i++
			}
			continue
		}

		out = append(out, ch)
		i++
	}
	return out
}

// trailingCommaRe matches a comma that is only followed by whitespace and then
// a closing brace/bracket – i.e. a trailing comma that standard JSON rejects.
var trailingCommaRe = regexp.MustCompile(`,(\s*[}\]])`)

// removeTrailingCommas strips trailing commas left behind after comment removal.
// It works on already-comment-stripped bytes, so the only remaining commas
// before } / ] are genuine trailing commas.
func removeTrailingCommas(data []byte) []byte {
	return trailingCommaRe.ReplaceAll(data, []byte("$1"))
}
