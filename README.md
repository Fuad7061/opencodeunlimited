# OpenCode Unlimited

A lightweight, high-speed, single-container **OpenAI-compatible API gateway** + **Admin-Key-protected Web Control Plane** for OpenCode's free-tier models and DeepAI's anonymous chat & image generation/editing models.

Designed for **zero-setup deployment** from GitHub (`https://github.com/Fuad7061/opencodeunlimited`) to any Linux VPS via **Coolify (Dockerfile)**.

---

## Features

- **Unified OpenAI-Compatible API (`/v1`)**:
  - `GET /v1/models`: Dynamically syncs live models from `https://opencode.ai/zen/v1/models` and `https://deepai.org/styles` (120+ image styles + 11 DeepAI chat models + all OpenCode free-tier models).
  - `POST /v1/chat/completions`: Supports SSE streaming and non-streaming JSON across OpenCode free-tier models (`opencode2api` `v1.4.5` + native Go 4-gate fallback) and DeepAI anonymous chat (`tryit` MD5 keygen).
  - `POST /v1/images/generations` & `POST /v1/images/edits`: Zero-key DeepAI image generation & editing (`text2img`, `fantasy-world-generator`, `cyberpunk-generator`, 120+ styles, `image-editor`) with automatic `tryit` + `deepai_device_id` auth.
- **Automatic Egress & Quota Rotation**:
  - Built-in **userspace Cloudflare WARP pool** (`opencode2api`, no `/dev/net/tun` or `systemd` needed) with auto-detected routed IPv6 `/64` prefix binding.
  - Built-in **Tor SOCKS5 fallback** (`127.0.0.1:19050`) with automatic `SIGNAL NEWNYM` circuit rotation (`ControlPort 19051`) on `429` / `403` / `401`.
  - Custom `PROXIES` list support.
- **Admin-Key Protected 6-Tab Dashboard (`/`)**:
  - **Overview**: Live engine/WARP status, model counts, IPv6 `/64`, uptime, and live logs.
  - **Playground**: Multi-turn SSE streaming chat UI for OpenCode and DeepAI models.
  - **Image Playground**: Searchable 120+ DeepAI styles + Image Edit mode.
  - **OpenCode**: Live-synced model catalog + 4-Gate upstream diagnostic probe.
  - **DeepAI**: Built-in anonymous proxy status & model launcher.
  - **API Docs (cURL)**: Ready-to-copy cURL and Python SDK examples pre-filled with your endpoint & key.
  - **Settings & Egress**: Inline-editable Client `API_KEY`s, `ADMIN_KEY`, WARP, Tor, custom proxies, and performance tuning.

---

## Deploy on Coolify (GitHub → VPS)

1. Push this repository to `https://github.com/Fuad7061/opencodeunlimited`.
2. In **Coolify**, create a new **Resource → Git Repository** pointing to your repo.
3. Set **Build Pack** to **Dockerfile**.
4. Set **Port** to `8080` and **Healthcheck Path** to `/healthz`.
5. *(Recommended)* Mount a persistent volume at `/var/lib/opencode2api` so keys and settings persist across redeploys.
6. *(Optional)* Set `API_KEY` and `ADMIN_KEY` in Coolify Environment Variables. If omitted, secure random keys are auto-generated on first boot and printed in the container logs.
7. Click **Deploy**.

---

## Environment Variables

| Variable | Default | Description |
|---|---|---|
| `PORT` | `8080` | HTTP port for `/v1/*`, Dashboard (`/`), and `/healthz` |
| `API_KEY` | *(auto-generated)* | Client Bearer token(s), comma-separated |
| `ADMIN_KEY` | *(auto-generated)* | Required to unlock the Admin Dashboard |
| `WARP_ACCEPT_TOS` | `1` | Accepts Cloudflare WARP Terms of Service |
| `WARP_ENABLED` | `true` | Enables built-in userspace WARP pool |
| `WARP_POOL_SIZE` | `6` | WARP exits in the pool (`1`–`32`) |
| `WARP_SOURCE_IPV6` | `auto` | Auto-detects routed IPv6 `/64`, or set explicitly |
| `WARP_STACK` | `auto` | `ipv6` (when `/64` detected), `dual`, or `ipv4` |
| `ENABLE_TOR` | `1` | Runs local Tor SOCKS5 (`19050`) + `NEWNYM` rotation |
| `PROXIES` | *(empty)* | Comma-separated custom proxies (`socks5://...`, `http://...`) |
| `DEEPAI_API_KEY` | *(empty)* | Optional paid DeepAI key (leave empty for free anonymous mode) |

---

## Local Verification

```bash
cd gateway && go test -v ./...
```
