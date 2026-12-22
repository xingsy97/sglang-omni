package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/sgl-project/sglang-omni/Voxt/internal/httpapi"
	"github.com/sgl-project/sglang-omni/Voxt/internal/i18n"
	"github.com/sgl-project/sglang-omni/Voxt/internal/settings"
)

type httpAPIViewState struct {
	Enabled         bool     `json:"enabled,omitempty"`
	Running         bool     `json:"running,omitempty"`
	EnvOverride     bool     `json:"env_override,omitempty"`
	Addr            string   `json:"addr,omitempty"`
	DefaultAddr     string   `json:"default_addr,omitempty"`
	StatusText      string   `json:"status_text,omitempty"`
	ErrorText       string   `json:"error_text,omitempty"`
	CurlExample     string   `json:"curl_example,omitempty"`
	AgentPrompt     string   `json:"agent_prompt,omitempty"`
	InFlight        int      `json:"in_flight,omitempty"`
	ShowLastRequest bool     `json:"show_last_request,omitempty"`
	LastRequest     string   `json:"last_request,omitempty"`
	RequestLines    []string `json:"request_lines,omitempty"`
}

type httpAPIStateInput struct {
	Pref          settings.HTTPAPI
	Running       bool
	Addr          string
	ActiveToken   string
	HistoryAccess bool
	LastErr       string
	EnvOverride   bool
	InFlight      int
	Requests      []httpapi.RequestEvent
	Now           time.Time
}

func buildHTTPAPIViewState(translator *i18n.Translator, input httpAPIStateInput) httpAPIViewState {
	now := input.Now
	if now.IsZero() {
		now = time.Now()
	}
	st := httpAPIViewState{
		Enabled:         input.Pref.Enabled,
		Running:         input.Running,
		EnvOverride:     input.EnvOverride,
		Addr:            input.Addr,
		DefaultAddr:     settings.DefaultHTTPAPIListen,
		ErrorText:       strings.TrimSpace(input.LastErr),
		InFlight:        input.InFlight,
		ShowLastRequest: input.Running || len(input.Requests) > 0,
		LastRequest:     translator.T("No requests yet"),
	}
	switch {
	case input.EnvOverride && input.Running:
		st.StatusText = translator.T("Running on http://%s (set by command line or environment)", input.Addr)
	case input.Running:
		st.StatusText = translator.T("Running on http://%s", input.Addr)
	case input.LastErr != "":
		st.StatusText = translator.T("Could not start")
	default:
		st.StatusText = translator.T("Off")
	}
	token := strings.TrimSpace(input.Pref.Token)
	if input.Running && input.EnvOverride {
		token = strings.TrimSpace(input.ActiveToken)
	}
	if input.Running && input.Addr != "" {
		st.CurlExample = buildHTTPAPICurlExample(input.Addr, token)
	}
	promptAddr := input.Addr
	if promptAddr == "" {
		promptAddr = input.Pref.ListenOrDefault()
	}
	st.AgentPrompt = buildHTTPAPIAgentPrompt(promptAddr, token, input.Running, input.HistoryAccess)

	for _, ev := range input.Requests {
		st.RequestLines = append(st.RequestLines, httpAPIRequestLineFor(translator, ev, now))
	}
	if input.InFlight > 0 {
		st.LastRequest = translator.N(input.InFlight, "Handling %d request…", "Handling %d requests…", input.InFlight)
	} else if len(st.RequestLines) > 0 {
		st.LastRequest = st.RequestLines[0]
	}
	return st
}

func httpAPIRequestLineFor(translator *i18n.Translator, ev httpapi.RequestEvent, now time.Time) string {
	status := fmt.Sprintf("%d", ev.Status)
	if ev.AuthFailed {
		status = translator.T("%d (blocked)", ev.Status)
	}
	who := strings.TrimSpace(ev.RemoteIP)
	if client := strings.TrimSpace(ev.Client); client != "" {
		if who != "" {
			who = fmt.Sprintf("%s (%s)", client, who)
		} else {
			who = client
		}
	}
	if who == "" {
		who = translator.T("Unknown client")
	}
	parts := []string{
		translator.DateTimeAt(ev.At, now),
		strings.TrimSpace(ev.Method + " " + ev.Path),
		status,
		fmt.Sprintf("%d ms", ev.DurationMS),
		who,
	}
	return strings.Join(parts, " · ")
}

func httpAPIClientHost(addr string) (clientHost string, isWildcard bool) {
	host := strings.TrimSpace(addr)
	if strings.HasPrefix(host, "0.0.0.0:") {
		return "127.0.0.1:" + strings.TrimPrefix(host, "0.0.0.0:"), true
	}
	if strings.HasPrefix(host, "[::]:") {
		return "127.0.0.1:" + strings.TrimPrefix(host, "[::]:"), true
	}
	if strings.HasPrefix(host, ":") {
		return "127.0.0.1" + host, true
	}
	return host, false
}

func buildHTTPAPICurlExample(addr, token string) string {
	host, _ := httpAPIClientHost(addr)
	if token != "" {
		return fmt.Sprintf(`curl -H "Authorization: Bearer %s" http://%s/v1/status`, token, host)
	}
	return fmt.Sprintf("curl http://%s/v1/status", host)
}

// buildHTTPAPIAgentPrompt returns a self-contained, ready-to-paste instruction
// block that teaches a coding agent how to interact with this Voxt HTTP API.
func buildHTTPAPIAgentPrompt(addr, token string, running, historyAccess bool) string {
	host, wildcard := httpAPIClientHost(addr)
	baseURL := "http://" + host

	var b strings.Builder
	b.WriteString("You can interact with my local Voxt HTTP API for speech-to-text transcription, translation, text rewriting, personal dictionary access, and dictation history.\n\n")
	b.WriteString("## Connection\n")
	fmt.Fprintf(&b, "- Base URL: %s\n", baseURL)
	if wildcard {
		fmt.Fprintf(&b, "- Bound address: %s (use this machine's LAN IP instead of 127.0.0.1 when calling from another device)\n", strings.TrimSpace(addr))
	}
	if token != "" {
		fmt.Fprintf(&b, "- Auth header (required on all endpoints except /v1/health): `Authorization: Bearer %s` (or `X-API-Key: %s`)\n", token, token)
	} else {
		b.WriteString("- Auth: none configured (loopback only)\n")
	}
	if !running {
		b.WriteString("- Note: the HTTP API is currently turned off in Voxt Settings -> Privacy -> HTTP API; enable it before sending requests.\n")
	}

	b.WriteString("\n## Endpoints\n")
	b.WriteString("- `GET /v1/health` -> `{\"ok\": true}` (no auth)\n")
	b.WriteString("- `GET /v1/status` -> active ASR/LLM models, version, dictionary count, and endpoints\n")
	b.WriteString("- `POST /v1/audio/transcriptions` -> OpenAI Whisper-compatible multipart upload (`file`, optional `language`, `response_format=json|verbose_json|text|srt`). Voxt extras: `enhance=true` (personal dictionary + snippets + LLM cleanup), `use_dictionary=true|false`, `mode=transcribe|translate|rewrite`, `target_lang`, `instruction`, `selection`\n")
	b.WriteString("- `POST /v1/transcribe` -> full Voxt pipeline (`enhance` defaults to `true`). Accepts multipart `file`, raw `audio/*`, or JSON `{\"text\":\"...\",\"language\":\"...\",\"enhance\":true,\"use_dictionary\":true}`\n")
	b.WriteString("- `POST /v1/translate` -> translate audio or JSON `{\"text\":\"...\",\"target_lang\":\"en\",\"language\":\"zh\",\"use_dictionary\":true}`\n")
	b.WriteString("- `POST /v1/rewrite` -> rewrite selected text using spoken audio instruction or JSON `{\"instruction\":\"...\",\"selection\":\"...\",\"use_dictionary\":true}`\n")
	b.WriteString("- `GET /v1/dictionary?q=<query>` -> list personal dictionary terms (`{\"terms\":[...],\"total\":N}`)\n")
	b.WriteString("- `POST /v1/dictionary/import` -> import terms via multipart `file` (+ optional `dry_run=true`) or JSON `{\"name\":\"terms.txt\",\"content\":\"...\",\"dry_run\":false}`\n")
	if historyAccess {
		b.WriteString("- `GET /v1/history/status` and `GET /v1/history?day=YYYY-MM-DD&since=...&until=...&kind=transcribe|translate|rewrite&format=json|jsonl|md` -> enabled\n")
	} else {
		b.WriteString("- `GET /v1/history/status` and `GET /v1/history` -> currently disabled (enable History access in Voxt Settings -> Privacy to read history)\n")
	}

	b.WriteString("\nAudio uploads accept WAV, MP3, M4A, FLAC, OGG, or WebM (up to 25 MB).\n\n")
	b.WriteString("## Quick examples\n")
	authFlag := ""
	pyKey := "voxt"
	if token != "" {
		authFlag = fmt.Sprintf(` -H "Authorization: Bearer %s"`, token)
		pyKey = token
	}
	b.WriteString("```bash\n")
	fmt.Fprintf(&b, "# Check status\ncurl%s %s/v1/status\n\n", authFlag, baseURL)
	fmt.Fprintf(&b, "# Transcribe audio with Voxt dictionary + LLM cleanup\ncurl -X POST%s -F file=@recording.wav %s/v1/transcribe\n\n", authFlag, baseURL)
	fmt.Fprintf(&b, "# Clean up or translate text via JSON\ncurl -X POST%s -H \"Content-Type: application/json\" \\\n  -d '{\"text\":\"...\",\"target_lang\":\"en\"}' %s/v1/translate\n", authFlag, baseURL)
	b.WriteString("```\n\n")
	b.WriteString("```python\nfrom openai import OpenAI\n\n")
	fmt.Fprintf(&b, "client = OpenAI(base_url=%q, api_key=%q)\n", baseURL+"/v1", pyKey)
	b.WriteString("with open(\"recording.wav\", \"rb\") as f:\n")
	b.WriteString("    res = client.audio.transcriptions.create(\n")
	b.WriteString("        model=\"voxt\", file=f, extra_body={\"enhance\": True}\n")
	b.WriteString("    )\nprint(res.text)\n```\n")
	return b.String()
}
