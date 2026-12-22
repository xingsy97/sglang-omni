# Voxt HTTP API (Opt-In Network Endpoint)

Voxt ships with an **opt-in** built-in HTTP API so other local tools, scripts, AI agents, or LAN clients can call Voxt's full voice-to-text pipeline over the network:

> **Audio → Local ASR (MLX / CUDA / Whisper) → Personal Dictionary & Snippets → Local/Remote LLM Cleanup, Translation, or Rewrite**

By default the HTTP server is **off**. It starts only when you explicitly pass `--http-listen` / `VOXTNEW_HTTP_LISTEN` to the GUI app, or run the headless `Voxt serve` subcommand.

## Running the Server

### 1. Inside the Voxt App (Recommended)

Open **Settings → Privacy → HTTP API** (设置 → 隐私 → HTTP API):

1. Toggle **Enable HTTP API** (`Allow network calls`) on.
2. Set **Listen address** (default `127.0.0.1:18765` for local-only, or `0.0.0.0:18765` for LAN / Tailscale).
3. Enter an **API token** or click **Generate** to create a random `voxt_...` token (required for non-loopback addresses).
4. Click **Apply** — the server starts/restarts live with no app relaunch required, and your settings are saved in Voxt's SQLite database so the HTTP API starts automatically on future launches.

### 2. Headless CLI mode (`Voxt serve`)

Ideal for Linux servers, WSL/Docker/GPU workstations, or background automation without opening a GUI window:

```bash
# Localhost only (no token required)
Voxt serve --listen 127.0.0.1:18765

# Exposed to LAN / Tailscale (Bearer token required)
Voxt serve --listen 0.0.0.0:18765 --token "your-strong-secret"
```

Optional flags:

| Flag | Environment variable | Default | Purpose |
|---|---|---|---|
| `--listen` | `VOXTNEW_HTTP_LISTEN` | `127.0.0.1:18765` | TCP bind address (`host:port`) |
| `--token` | `VOXTNEW_HTTP_TOKEN` | _(empty)_ | Shared secret checked via `Authorization: Bearer <token>` or `X-API-Key: <token>` |
| `--cors-origin` | `VOXTNEW_HTTP_CORS_ORIGIN` | _(empty)_ | Optional `Access-Control-Allow-Origin` header |
| `--allow-unauth` | `VOXTNEW_HTTP_ALLOW_UNAUTH` | `false` | Explicitly allow binding to a non-loopback interface without `--token` (unsafe on untrusted networks) |
| `--data-dir` | `VOXTNEW_DATA_DIR` | Voxt data dir | Isolated SQLite DB + settings + models directory |

### 3. Command-line / environment override alongside the GUI app

Pass the flags or environment variables when launching Voxt:

```bash
VOXTNEW_HTTP_LISTEN=127.0.0.1:18765 VOXTNEW_HTTP_TOKEN=my-secret ./Voxt
# or
./Voxt --http-listen 127.0.0.1:18765 --http-token my-secret
```

## Security Model

- **Off by default**: no listening TCP socket is opened unless explicitly enabled.
- **Refuses unauthenticated LAN exposure**: binding to any non-loopback address (`0.0.0.0`, `::`, LAN IP) fails at startup unless `--token` / `VOXTNEW_HTTP_TOKEN` is set (or `--allow-unauth` is explicitly passed).
- **Constant-time token comparison**: every endpoint except `GET /v1/health` (and CORS `OPTIONS` preflight) enforces `Authorization: Bearer <token>` or `X-API-Key: <token>` when a token is configured.
- **Upload size guard**: requests default to a 100 MiB ceiling (`413 payload_too_large`).
- **History privacy preserved**: `GET /v1/history` enforces Voxt's `history_access` setting (`403 history_access_disabled` when off) and writes an audit entry (`program: "http-api"`) on every read.

## Endpoints

| Method & Path | Description |
|---|---|
| `GET /v1/health` | Unauthenticated liveness probe (`{"ok":true}`) |
| `GET /v1/status` | Runtime status, OS/arch, active ASR/LLM model IDs & readiness, dictionary term count, history access flag |
| `POST /v1/audio/transcriptions` | **OpenAI Whisper-compatible** endpoint (`multipart/form-data` `file` or raw `audio/*` body). Supports `response_format` (`json`, `text`, `srt`, `verbose_json`), `language`, plus Voxt extensions `enhance=true`, `use_dictionary`, `mode=transcribe\|translate\|rewrite`, `target_lang`, `instruction`, `selection`. |
| `POST /v1/transcribe` | Voxt-native transcription/cleanup endpoint (**`enhance=true` by default** — accepts audio upload or JSON `{"text":"..."}`, runs ASR + personal dictionary + snippets + LLM cleanup). Returns `text`, `heard`, `language`, `duration_ms`, `enhanced`, `asr_model`, `llm_model`, `profile`, `segments`. |
| `POST /v1/translate` | Translate audio (multipart / raw audio) or JSON `{"text":"...","target_lang":"English"}` using Voxt's dictionary-aware translation prompt. |
| `POST /v1/rewrite` | Voice-directed rewrite or Q&A: JSON `{"instruction":"...","selection":"..."}` or spoken audio + `selection` field. |
| `GET /v1/dictionary` | List personal dictionary terms (`?q=` optional filter). |
| `POST /v1/dictionary/import` | Import personal dictionary terms via JSON `{"name":"terms.txt","content":"...","dry_run":false}` or multipart `file` (+ optional `dry_run=true`). |
| `GET /v1/history/status` | History retention status and finished entry count (requires `history_access` enabled). |
| `GET /v1/history` | Export history (`?format=json\|jsonl\|md`, `?day=YYYY-MM-DD` or `?since=&until=`, `?kind=`, `?as=`). Requires `history_access` enabled. |

## Examples

### OpenAI Python SDK

```python
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:18765/v1", api_key="your-strong-secret")
with open("voice.wav", "rb") as f:
    result = client.audio.transcriptions.create(
        model="voxt",
        file=f,
        extra_body={"enhance": "true"},
    )
print(result.text)
```

### `curl`

```bash
# Full Voxt pipeline (ASR + personal dictionary + snippets + LLM cleanup)
curl -X POST http://127.0.0.1:18765/v1/transcribe \
  -H "Authorization: Bearer your-strong-secret" \
  -F "file=@voice.wav"

# Translate text
curl -X POST http://127.0.0.1:18765/v1/translate \
  -H "Authorization: Bearer your-strong-secret" \
  -H "Content-Type: application/json" \
  -d '{"text":"请帮我检查一下 CUDA 环境的兼容性","target_lang":"English"}'

# Rewrite selected text
curl -X POST http://127.0.0.1:18765/v1/rewrite \
  -H "Authorization: Bearer your-strong-secret" \
  -H "Content-Type: application/json" \
  -d '{"instruction":"make this concise and polite","selection":"hey fix this asap"}'
```
