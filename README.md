# LyraGate

[![Go](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white)](go.mod)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

LyraGate is a self-hosted, OpenAI-compatible HTTP gateway written in Go that proxies `/v1/models` and `/v1/chat/completions` to the Google Cloud Code API using your own OAuth tokens.

It is designed for safe, predictable personal or team operation on loopback (`127.0.0.1`), with per-account pacing, adaptive quota gating, automatic thinking-variant consolidation, per-account model entitlement locks, and a built-in server-rendered admin panel.

## Key Features

- **Automatic Model Variant Grouping:** Upstream models split across level suffixes (`-minimal`, `-low`, `-medium`, `-high`, `-xhigh`) are automatically grouped under a single base model ID in `/v1/models` with a `thinking_levels` list. Clients pass `reasoning_effort` (e.g. `low`, `medium`, `high`, `xhigh`) to route to the matching upstream variant, while direct suffixed IDs remain supported for backward compatibility.
- **Admin Model Visibility Controls:** Hide or restore legacy models from `/v1/models` directly in the admin panel using exact model IDs or glob patterns (such as `gemini-2.5-*` or `tab_*`). Changes persist across restarts without restarting the service and do not block direct `/v1/chat/completions` calls.
- **Per-Account Model Locks:** Parses `-disabled` entries from each account's `fetchAvailableModels` response, persists locked models per account, and rejects unavailable models locally with HTTP 403 before touching upstream.
- **Adaptive Quota Gate:** Tracks dual-bucket quotas (5-hour and weekly) on demand with a 10% cutoff, 25% warning threshold, proto3 zero-fraction handling, and automatic preflight recovery when a family clears `unavailable`.
- **Optional Seamless Switch:** When enabled (`AG_GATEWAY_SEAMLESS_SWITCH=1`), atomically promotes a healthy `standby` account (with fresh quota > 25%) when the `active` account hits `QUOTA_EXHAUSTED` or preflight exhaustion, enforces a 1-hour switch-back dwell, and allows at most one redispatch per request.
- **Per-Account Pacing & Dedup:** Serializes in-flight requests per account/family with jittered intervals, RPM token-bucket limits, bounded queues, and a canonical-hash 429-only dedup guard.
- **Encrypted Store & Stop States:** Stores credentials and operational state in an AES-256-GCM encrypted file with atomic writes, read-only locked startup on key mismatch, a two-layer loop circuit breaker, global pause, and kill switch.
- **Zero-CDN Local Admin Panel:** Server-rendered HTML templates, hand-written CSS, and vendored HTMX embedded via `go:embed` at `/admin` and `/login`, secured with Argon2id passwords, `HttpOnly; SameSite=Strict` sessions, CSRF protection, and login rate limiting.

## Quick Start

### Prerequisites

- Go 1.27 or newer (see [go.mod](go.mod))
- Linux with `systemd` (recommended for production credential loading)

### Build

```bash
go build -o lyragate .
```

### Initialize & Run

1. Generate a 32-byte encryption key for the local store:

```bash
openssl rand -base64 32 > /etc/lyragate/store.key
chmod 600 /etc/lyragate/store.key
```

2. Set the admin panel password (stored as an Argon2id hash in `admin.hash`):

```bash
AG_GATEWAY_STATE_DIR=/var/lib/lyragate ./lyragate set-password
```

Optionally generate a bearer token for programmatic admin API access:

```bash
AG_GATEWAY_STATE_DIR=/var/lib/lyragate ./lyragate set-admin-token
```

3. Start the gateway:

```bash
AG_GATEWAY_LISTEN=127.0.0.1:8790 \
AG_GATEWAY_STATE_DIR=/var/lib/lyragate \
AG_GATEWAY_STORE_KEY="$(cat /etc/lyragate/store.key)" \
AG_GATEWAY_API_KEY="replace-with-your-api-key" \
AG_GATEWAY_SEAMLESS_SWITCH=0 \
./lyragate
```

4. Open `http://127.0.0.1:8790/login` (or forward the port over an SSH tunnel) to onboard accounts, assign active/standby roles per family, and manage model visibility.

## Configuration

| Environment Variable | Default | Description |
| :--- | :--- | :--- |
| `AG_GATEWAY_LISTEN` | `127.0.0.1:0` | Loopback bind address (e.g. `127.0.0.1:8790`). |
| `AG_GATEWAY_STATE_DIR` | *(required)* | Directory for `store.enc`, `admin.hash`, and activity logs. |
| `AG_GATEWAY_STORE_KEY` | *(none)* | 32-byte encryption key (base64 or hex). Optional when using `CREDENTIALS_DIRECTORY/store.key`. |
| `AG_GATEWAY_API_KEY` | *(none)* | Plaintext Bearer API key for `/v1/*` endpoints. |
| `AG_GATEWAY_API_KEY_HASH` | *(none)* | 64-char hex SHA-256 hash of the API key (preferred over `AG_GATEWAY_API_KEY`). |
| `AG_GATEWAY_SEAMLESS_SWITCH` | `0` | Set to `1` or `true` to enable automatic active/standby failover on quota exhaustion. |
| `AG_GATEWAY_OAUTH_CLIENT_ID` | *(none)* | OAuth client ID for browser-based account onboarding in the admin panel. |
| `AG_GATEWAY_OAUTH_CLIENT_SECRET` | *(none)* | OAuth client secret for browser-based account onboarding. |
| `AG_GATEWAY_ADMIN_PASSWORD` | *(none)* | Optional non-interactive password input for `./lyragate set-password`. |

## API Endpoints

| Endpoint | Method | Auth | Description |
| :--- | :--- | :--- | :--- |
| `/v1/models` | `GET` | Bearer API key | Grouped base models with `thinking_levels`, excluding hidden and `-disabled` entries. |
| `/v1/chat/completions` | `POST` | Bearer API key | OpenAI-compatible chat completions (non-streaming and SSE streaming, tool calls, `reasoning_effort`). |
| `/health` | `GET` | None | Secret-free JSON status (version, uptime, accounts, breaker, stop states, quota freshness). |
| `/login` | `GET`, `POST` | Password | Admin panel sign-in page. |
| `/admin` | `GET` | Session cookie | Admin operations dashboard. |

### Usage Examples

List grouped models:

```bash
curl -s http://127.0.0.1:8790/v1/models \
  -H "Authorization: Bearer replace-with-your-api-key"
```

Call a grouped model with `reasoning_effort` (works with OpenCode, VS Code extensions, or any OpenAI-compatible client):

```bash
curl -s http://127.0.0.1:8790/v1/chat/completions \
  -H "Authorization: Bearer replace-with-your-api-key" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gemini-4-hydrogen",
    "reasoning_effort": "low",
    "messages": [{"role": "user", "content": "Hello"}]
  }'
```

## Deployment (systemd)

Example unit using `systemd` `LoadCredential` so the store encryption key is never placed in process environment variables:

```ini
[Unit]
Description=LyraGate Gateway
After=network-online.target

[Service]
Type=simple
StateDirectory=lyragate
LoadCredential=store.key:/etc/lyragate/store.key
Environment=AG_GATEWAY_LISTEN=127.0.0.1:8790
Environment=AG_GATEWAY_API_KEY_HASH=<64-char-sha256-hex>
Environment=AG_GATEWAY_SEAMLESS_SWITCH=0
ExecStart=/usr/local/bin/lyragate
Restart=on-failure

[Install]
WantedBy=multi-user.target
```

## Security Model

- **Loopback-only server:** Intended to run on `127.0.0.1` behind an SSH tunnel or local client, with Host/Origin validation on admin routes.
- **No default credentials:** Admin passwords must be set explicitly via CLI (`set-password`) and are verified against an Argon2id hash stored in `admin.hash` (mode `0600`).
- **Fail-safe startup:** If the encrypted store key is missing or invalid, the gateway starts in read-only locked mode (returning HTTP 503 on `/v1/chat/completions`) instead of overwriting state.
- **Secret redaction:** Access tokens, refresh tokens, API keys, and validation URLs are redacted from structured logs and activity logs.

## Architecture & Documentation

- Module map: [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)
- Encrypted store format: [docs/store.md](docs/store.md)
- System design specification: [docs/FINAL-ag-gateway-v3-design-2026-11-27.md](docs/FINAL-ag-gateway-v3-design-2026-11-27.md)

*(Note: detailed internal architecture and design documents in `docs/` are written in Indonesian.)*

## License

Licensed under the [MIT License](LICENSE).
