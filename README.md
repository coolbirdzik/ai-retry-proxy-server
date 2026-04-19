# retry-proxy

A lightweight HTTP reverse proxy for OpenAI-compatible and Anthropic APIs that automatically retries failed requests instead of returning errors to the client. Configured using OpenCode's provider format.

## Features

- **Automatic retry** – retries on `429`, `500`, `502`, `503`, `504` with exponential backoff and jitter
- **Retry-After** – honours the `Retry-After` header on `429` responses
- **Transparent redirects** – follows `301`/`302` internally; the client never sees a redirect
- **Streaming (SSE)** – flushes chunks immediately, compatible with streaming responses from both OpenAI and Anthropic
- **API key injection** – store keys in the proxy config so clients never need them
- **Custom headers** – add static headers to every upstream request
- **OpenCode provider format** – the `provider` section is identical to `opencode.json`; supports JSONC (comments and trailing commas)
- **Zero dependencies** – Go stdlib only

## Installation

```bash
git clone <repo>
cd retry-proxy
go build -o retry-proxy .
```

Or run directly:

```bash
go run .
```

## Configuration

Default config file is `config.json`. The format is JSONC — comments (`//`, `/* */`) and trailing commas are allowed.

```jsonc
{
  // "provider" section is identical to OpenCode's opencode.json format
  "provider": {
    "anthropic": {
      "npm": "@ai-sdk/anthropic",
      "name": "Anthropic",
      "options": {
        "baseURL": "https://api.anthropic.com/v1",
        "apiKey": "${ANTHROPIC_API_KEY}"  // env var expansion supported
      }
    },
    "openai": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "OpenAI",
      "options": {
        "baseURL": "https://api.openai.com/v1",
        "apiKey": "${OPENAI_API_KEY}"
      }
    }
  },

  // Proxy-specific settings (not part of the OpenCode format)
  "proxy": {
    "listen": "0.0.0.0:8080",
    "log_level": "info",        // debug | info | warn | error
    "retry": {
      "max_attempts": 5,        // total tries (1 = no retry)
      "initial_delay": "500ms",
      "max_delay": "30s",
      "multiplier": 2.0,
      "jitter": true,
      "retry_on": [429, 500, 502, 503, 504]
    }
  }
}
```

### Provider options

| Field     | Description |
|-----------|-------------|
| `baseURL` | Upstream server URL. The proxy uses `scheme://host` from this value; the path component determines what path prefix clients should send. |
| `apiKey`  | Injected into every upstream request. If omitted, the client's own auth header is forwarded as-is. |
| `headers` | Map of static headers added to every upstream request. |

### Provider type detection

The proxy injects auth headers based on the `npm` field:

| `npm` value | Auth header used |
|-------------|-----------------|
| Contains `@ai-sdk/anthropic` | `x-api-key: <key>` + `anthropic-version` (added if missing) |
| Anything else | `Authorization: Bearer <key>` |

If `npm` is not set, the provider ID is used as a fallback (`anthropic` → Anthropic style).

## Routing

Each provider is exposed at `/{provider-id}/...`:

```
POST http://proxy:8080/anthropic/v1/messages        →  https://api.anthropic.com/v1/messages
POST http://proxy:8080/openai/v1/chat/completions   →  https://api.openai.com/v1/chat/completions
```

The proxy strips the `/{provider-id}` prefix and forwards the remaining path to `scheme://host` extracted from `baseURL`.

## Usage

```bash
# Use default config (config.json)
./retry-proxy

# Specify a different config file
./retry-proxy -config /path/to/my-config.json

# Override the listen address (takes priority over config)
./retry-proxy -listen :9090

# Combine flags
./retry-proxy -config prod.json -listen 0.0.0.0:8080
```

### Environment variables

`apiKey` values support `${VAR}` expansion at load time:

```bash
export ANTHROPIC_API_KEY=sk-ant-...
export OPENAI_API_KEY=sk-...
./retry-proxy
```

## OpenCode integration

While the proxy is running, point each provider's `baseURL` in your `opencode.json` to the proxy:

```jsonc
// opencode.json
{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "anthropic": {
      "npm": "@ai-sdk/anthropic",
      "options": {
        "baseURL": "http://localhost:8080/anthropic/v1"
      },
      "models": {
        "claude-sonnet-4-5": { "name": "Claude Sonnet 4.5" }
      }
    },
    "openai": {
      "npm": "@ai-sdk/openai-compatible",
      "options": {
        "baseURL": "http://localhost:8080/openai/v1"
      },
      "models": {
        "gpt-4o": { "name": "GPT-4o" }
      }
    }
  }
}
```

See `opencode.json.example` for a complete template.

## Accessing from WSL

The proxy binds to `0.0.0.0`, so WSL2 can reach it via the Windows host IP:

```bash
# Get Windows host IP from WSL
WINDOWS_IP=$(ip route show default | awk '{print $3}')

# Test
curl http://$WINDOWS_IP:8080/anthropic/v1/models
```

If the connection is refused, allow the port through Windows Firewall (PowerShell as Administrator):

```powershell
New-NetFirewallRule -DisplayName "retry-proxy" -Direction Inbound -Protocol TCP -LocalPort 8080 -Action Allow
```

## Project structure

```
retry-proxy/
├── main.go               # Entry point; -config and -listen flags
├── config.go             # Config types, JSONC parser, env var expansion
├── proxy.go              # HTTP handler, retry loop, redirect following, SSE streaming
├── config.json           # Proxy config (provider + proxy settings)
└── opencode.json.example # Sample opencode.json pointing to the proxy
```
