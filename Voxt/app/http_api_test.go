package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sgl-project/sglang-omni/Voxt/internal/asr"
	"github.com/sgl-project/sglang-omni/Voxt/internal/httpapi"
	"github.com/sgl-project/sglang-omni/Voxt/internal/snippet"
	"github.com/sgl-project/sglang-omni/Voxt/internal/store"
)

func makeTestToneWAV(durationMs int) []byte {
	samples := (16000 * durationMs) / 1000
	pcm := make([]byte, samples*2)
	for i := 0; i < samples; i++ {
		v := int16(1200)
		if i%2 == 0 {
			v = -1200
		}
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(v))
	}
	return asr.WAV(pcm, 16000)
}

func postMultipartAudio(t *testing.T, url, token string, wav []byte, fields map[string]string) (*http.Response, []byte) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("write field %s: %v", k, err)
		}
	}
	part, err := mw.CreateFormFile("file", "sample.wav")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := part.Write(wav); err != nil {
		t.Fatalf("write wav: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, url, &body)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp, raw
}

func postJSON(t *testing.T, url, token, payload string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(payload))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp, raw
}

func getHTTP(t *testing.T, url, token string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp, raw
}

func promptText(body map[string]any) string {
	var b strings.Builder
	msgs, _ := body["messages"].([]any)
	for _, m := range msgs {
		mm, _ := m.(map[string]any)
		b.WriteString(fmt.Sprint(mm["content"]))
		b.WriteByte('\n')
	}
	return b.String()
}

func TestHTTPAPIEndToEndPipeline(t *testing.T) {
	a, _, _ := newTestApp(t)
	defer a.closeHTTPAPI()

	asrFake := &fakeTranscriptions{text: "um please deploy sglang omni and drop my sig"}
	chatFake := &fakeChat{text: "Please deploy SGLang Omni and drop ⟦my sig⟧"}
	a.local = withChat(&fakeLocal{ASRP: asrFake}, chatFake)

	ctx := context.Background()
	// Seed personal dictionary term + snippet in real SQLite store.
	if err := a.lib.store.Dictionary().Put(ctx, store.Term{
		ID:      "term-1",
		Term:    "SGLang Omni",
		Aliases: []string{"sglang omni"},
		Note:    "multimodal serving engine",
		Enabled: true,
	}); err != nil {
		t.Fatalf("Dictionary.Put: %v", err)
	}
	snipJSON, err := (snippet.List{
		Snippets: []snippet.Snippet{{ID: "s1", Trigger: "my sig", Text: "Best regards, Voxt Team."}},
	}).Marshal()
	if err != nil {
		t.Fatalf("snippet.Marshal: %v", err)
	}
	if err := a.lib.store.Documents().Put(ctx, snippet.Key, snipJSON); err != nil {
		t.Fatalf("Documents.Put snippet: %v", err)
	}

	const tok = "e2e-test-token"
	addr, err := a.startHTTPAPI(httpapi.Config{ListenAddr: "127.0.0.1:0", Token: tok})
	if err != nil {
		t.Fatalf("startHTTPAPI: %v", err)
	}
	base := "http://" + addr

	// 1) Status check shows ready ASR + LLM + dictionary terms count.
	resp, body := getHTTP(t, base+"/v1/status", tok)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	var st httpapi.Status
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if !st.ASRReady || !st.LLMReady || st.DictionaryTerms != 1 {
		t.Fatalf("unexpected status: %+v", st)
	}

	// 2) Full Voxt transcribe pipeline via /v1/transcribe (WAV -> ASR -> dictionary + snippet -> LLM cleanup).
	wav := makeTestToneWAV(300)
	resp, body = postMultipartAudio(t, base+"/v1/transcribe", tok, wav, map[string]string{
		"enhance": "true",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/v1/transcribe status=%d body=%s", resp.StatusCode, body)
	}
	var tr httpapi.TranscribeResult
	if err := json.Unmarshal(body, &tr); err != nil {
		t.Fatalf("unmarshal transcribe: %v", err)
	}
	if !tr.Enhanced || tr.Text != "Please deploy SGLang Omni and drop Best regards, Voxt Team." {
		t.Fatalf("unexpected transcribe result: %+v", tr)
	}
	if tr.Heard != "um please deploy sglang omni and drop my sig" {
		t.Fatalf("heard mismatch: %q", tr.Heard)
	}
	reqs := chatFake.requests()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 LLM call, got %d", len(reqs))
	}
	prompt := promptText(reqs[0])
	if !strings.Contains(prompt, "SGLang Omni") || !strings.Contains(prompt, "⟦my sig⟧") {
		t.Fatalf("LLM prompt did not include personal dictionary + snippet:\n%s", prompt)
	}

	// 3) OpenAI-compatible /v1/audio/transcriptions raw mode (no LLM call).
	resp, body = postMultipartAudio(t, base+"/v1/audio/transcriptions", tok, wav, map[string]string{
		"model":           "voxt",
		"response_format": "json",
	})
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "um please deploy sglang omni") {
		t.Fatalf("openai raw transcription failed: %d %s", resp.StatusCode, body)
	}
	if len(chatFake.requests()) != 1 {
		t.Fatalf("raw OpenAI transcription should not invoke LLM, got %d calls", len(chatFake.requests()))
	}

	// 4) Translate text via /v1/translate.
	chatFake.set("请部署 SGLang Omni。", 0)
	resp, body = postJSON(t, base+"/v1/translate", tok, `{"text":"Please deploy SGLang Omni.","target_lang":"Chinese"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/v1/translate failed: %d %s", resp.StatusCode, body)
	}
	var tl httpapi.TranslateResult
	if err := json.Unmarshal(body, &tl); err != nil || tl.Text != "请部署 SGLang Omni。" || tl.TargetLanguage != "Chinese" {
		t.Fatalf("unexpected translate result: %+v err=%v", tl, err)
	}

	// 5) Rewrite via /v1/rewrite (spoken audio + selected text).
	asrFake.text = "make this concise"
	chatFake.set("Deploy SGLang Omni.", 0)
	resp, body = postMultipartAudio(t, base+"/v1/rewrite", tok, wav, map[string]string{
		"selection": "Could you please deploy SGLang Omni when you have time?",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/v1/rewrite failed: %d %s", resp.StatusCode, body)
	}
	var rw httpapi.RewriteResult
	if err := json.Unmarshal(body, &rw); err != nil || rw.Text != "Deploy SGLang Omni." || rw.Instruction != "make this concise" {
		t.Fatalf("unexpected rewrite result: %+v err=%v", rw, err)
	}
}

func TestHTTPAPIDictionaryImportAndHistoryPrivacy(t *testing.T) {
	a, _, _ := newTestApp(t)
	defer a.closeHTTPAPI()
	a.local = readyLocal()

	ctx := context.Background()
	if err := a.lib.store.History().Put(ctx, store.Entry{
		ID:        "hist-1",
		Kind:      store.KindTranscribe,
		Status:    store.StatusDone,
		RawText:   "raw hello",
		Result:    "Hello from history.",
		AppName:   "Terminal",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("History.Put: %v", err)
	}

	addr, err := a.startHTTPAPI(httpapi.Config{ListenAddr: "127.0.0.1:0"})
	if err != nil {
		t.Fatalf("startHTTPAPI: %v", err)
	}
	base := "http://" + addr

	// Dictionary import persists to SQLite and is visible via GET /v1/dictionary.
	resp, body := postJSON(t, base+"/v1/dictionary/import", "", `{"name":"terms.txt","content":"Wayland\nPipeWire\n"}`)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"added":2`) {
		t.Fatalf("dictionary import failed: %d %s", resp.StatusCode, body)
	}
	resp, body = getHTTP(t, base+"/v1/dictionary?q=Wayland", "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"Term":"Wayland"`) {
		t.Fatalf("dictionary list failed: %d %s", resp.StatusCode, body)
	}

	// History access defaults to OFF -> 403.
	resp, _ = getHTTP(t, base+"/v1/history", "")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when history access disabled, got %d", resp.StatusCode)
	}

	// Enable history access -> 200 and audit entry persisted to documents store.
	done := make(chan struct{})
	a.post(func() {
		a.prefs.Privacy.HistoryAccess = true
		close(done)
	})
	<-done

	resp, body = getHTTP(t, base+"/v1/history?format=json", "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Hello from history.") {
		t.Fatalf("history export failed: %d %s", resp.StatusCode, body)
	}
	resp, body = getHTTP(t, base+"/v1/history/status", "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"entries":1`) {
		t.Fatalf("history status failed: %d %s", resp.StatusCode, body)
	}

	// Verify audit trail captured the HTTP API read.
	rawAudit, ok, err := a.lib.store.Documents().Get(ctx, historyReadsDoc)
	if err != nil || !ok || !strings.Contains(string(rawAudit), `"program":"http-api"`) {
		t.Fatalf("expected http-api audit entry, ok=%v err=%v raw=%s", ok, err, string(rawAudit))
	}
}

func TestHTTPAPIConcurrentRequests(t *testing.T) {
	a, _, _ := newTestApp(t)
	defer a.closeHTTPAPI()

	asrFake := &fakeTranscriptions{text: "parallel speech"}
	chatFake := &fakeChat{text: "Parallel speech."}
	a.local = withChat(&fakeLocal{ASRP: asrFake}, chatFake)

	addr, err := a.startHTTPAPI(httpapi.Config{ListenAddr: "127.0.0.1:0"})
	if err != nil {
		t.Fatalf("startHTTPAPI: %v", err)
	}
	base := "http://" + addr
	wav := makeTestToneWAV(200)

	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var req *http.Request
			if id%2 == 0 {
				var body bytes.Buffer
				mw := multipart.NewWriter(&body)
				_ = mw.WriteField("enhance", "true")
				part, _ := mw.CreateFormFile("file", "p.wav")
				_, _ = part.Write(wav)
				_ = mw.Close()
				req, _ = http.NewRequest(http.MethodPost, base+"/v1/transcribe", &body)
				req.Header.Set("Content-Type", mw.FormDataContentType())
			} else {
				req, _ = http.NewRequest(http.MethodGet, base+"/v1/status", nil)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				errs <- err
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				raw, _ := io.ReadAll(resp.Body)
				errs <- fmt.Errorf("worker %d: status=%d body=%s", id, resp.StatusCode, raw)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent request failed: %v", err)
	}
}

func TestHTTPAPIConfigFromEnvAndArgs(t *testing.T) {
	t.Setenv("VOXTNEW_HTTP_LISTEN", "127.0.0.1:19999")
	t.Setenv("VOXTNEW_HTTP_TOKEN", "env-tok")
	t.Setenv("VOXTNEW_HTTP_CORS_ORIGIN", "*")
	t.Setenv("VOXTNEW_HTTP_ALLOW_UNAUTH", "1")

	cfg, ok := httpAPIConfigFromEnvAndArgs([]string{"--http-listen", "0.0.0.0:18888", "--http-token=cli-tok"})
	if !ok {
		t.Fatal("expected config enabled")
	}
	if cfg.ListenAddr != "0.0.0.0:18888" || cfg.Token != "cli-tok" || cfg.CORSOrigin != "*" || !cfg.AllowUnauthenticatedNetwork {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}
}

func TestServeCLILifecycle(t *testing.T) {
	tmp := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ready := make(chan string, 1)
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- serveCLI(ctx, []string{
			"--listen", "127.0.0.1:0",
			"--token", "cli-secret",
			"--data-dir", tmp,
		}, &stdout, &stderr, func(addr string) {
			ready <- addr
		})
	}()

	var addr string
	select {
	case addr = <-ready:
	case code := <-done:
		t.Fatalf("serveCLI exited early (code=%d): stderr=%s", code, stderr.String())
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for serve CLI")
	}

	resp, body := getHTTP(t, "http://"+addr+"/v1/health", "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"ok":true`) {
		t.Fatalf("serve CLI health failed: %d %s", resp.StatusCode, body)
	}

	resp, _ = getHTTP(t, "http://"+addr+"/v1/status", "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("serve CLI status without token = %d, want 401", resp.StatusCode)
	}

	resp, body = getHTTP(t, "http://"+addr+"/v1/status", "cli-secret")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"endpoints"`) {
		t.Fatalf("serve CLI status with token failed: %d %s", resp.StatusCode, body)
	}

	// Dictionary import exercises re-entrant a.post (commandImported -> loadDict -> async -> post).
	resp, body = postJSON(t, "http://"+addr+"/v1/dictionary/import", "cli-secret", `{"name":"cli.txt","content":"SGLang Omni\nPipeWire\n"}`)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"added":2`) {
		t.Fatalf("serve CLI dictionary import failed: %d %s", resp.StatusCode, body)
	}
	resp, body = getHTTP(t, "http://"+addr+"/v1/dictionary?q=SGLang", "cli-secret")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"Term":"SGLang Omni"`) {
		t.Fatalf("serve CLI dictionary query failed: %d %s", resp.StatusCode, body)
	}
	resp, _ = getHTTP(t, "http://"+addr+"/v1/history", "cli-secret")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("serve CLI history disabled = %d, want 403", resp.StatusCode)
	}

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("serveCLI exited with code %d: %s", code, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveCLI did not shut down in time")
	}
}

func TestHTTPAPISettingsUIAndHotReload(t *testing.T) {
	a, _, tt := newTestApp(t)
	defer a.closeHTTPAPI()

	if a.settings.Get().Privacy.HTTPAPI.Enabled {
		t.Fatal("HTTP API should be off by default")
	}

	// Open Settings -> Privacy and verify HTTP API controls render.
	openPrivacy(t, a, tt)
	tt.Scroll(float32(windowWidth)*0.6, 900, 0, 10000)
	frames(tt)
	if !has(tt, "Enable HTTP API") || !has(tt, "Listen address") || !has(tt, "API token") || !has(tt, "Copy agent prompt") {
		t.Fatalf("HTTP API section missing from Privacy settings: %q", firstTexts(tt))
	}

	var copied string
	a.copyText = func(text string) error {
		copied = text
		return nil
	}

	// Configure ephemeral loopback port, generate a token, and turn HTTP API ON live.
	a.saveHTTPAPIConfig("127.0.0.1:0", "")
	a.generateHTTPAPIToken()
	tok := a.settings.Get().Privacy.HTTPAPI.Token
	if !strings.HasPrefix(tok, "voxt_") || len(tok) < 20 {
		t.Fatalf("unexpected generated token: %q", tok)
	}
	a.setHTTPAPIEnabled(true)
	if !a.httpAPI.running || a.httpAPI.addr == "" {
		t.Fatalf("expected HTTP API running after enabling, err=%q", a.httpAPI.lastErr)
	}

	// Copy agent prompt should produce a self-contained prompt with the active URL and token.
	a.copyHTTPAPIAgentPrompt()
	for _, want := range []string{
		"http://" + a.httpAPI.addr,
		"Authorization: Bearer " + tok,
		"POST /v1/audio/transcriptions",
		"POST /v1/transcribe",
		"POST /v1/translate",
		"POST /v1/rewrite",
		"from openai import OpenAI",
	} {
		if !strings.Contains(copied, want) {
			t.Fatalf("copied agent prompt missing %q:\n%s", want, copied)
		}
	}

	// Live HTTP endpoint immediately enforces the generated token.
	resp, _ := getHTTP(t, "http://"+a.httpAPI.addr+"/v1/status", "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", resp.StatusCode)
	}
	resp, _ = getHTTP(t, "http://"+a.httpAPI.addr+"/v1/status", tok)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("auth status = %d, want 200", resp.StatusCode)
	}

	// Non-loopback without token reports an inline error cleanly and stops server.
	a.saveHTTPAPIConfig("0.0.0.0:18765", "")
	if a.httpAPI.running || a.httpAPI.lastErr == "" {
		t.Fatalf("expected non-loopback without token to fail, running=%v err=%q", a.httpAPI.running, a.httpAPI.lastErr)
	}

	// Re-apply valid loopback + token, then simulate app restart via openHTTPAPI().
	a.saveHTTPAPIConfig("127.0.0.1:0", "persisted-secret")
	if !a.httpAPI.running {
		t.Fatalf("expected HTTP API running again, err=%q", a.httpAPI.lastErr)
	}
	a.closeHTTPAPI()
	a.openHTTPAPI()
	if !a.httpAPI.running || a.httpAPI.addr == "" {
		t.Fatalf("expected openHTTPAPI to auto-start from persisted settings, err=%q", a.httpAPI.lastErr)
	}
	resp, _ = getHTTP(t, "http://"+a.httpAPI.addr+"/v1/status", "persisted-secret")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("restarted server auth status = %d, want 200", resp.StatusCode)
	}

	// Turn HTTP API OFF live and confirm listener stops cleanly.
	a.setHTTPAPIEnabled(false)
	if a.httpAPI.running || a.settings.Get().Privacy.HTTPAPI.Enabled {
		t.Fatalf("expected HTTP API stopped and persisted false")
	}
}

func TestHTTPAPIRequestAuditNotificationsAndTray(t *testing.T) {
	a, _, tt := newTestApp(t)
	defer a.closeHTTPAPI()

	// Start HTTP API with a token and verify tray menu shows live status.
	a.saveHTTPAPIConfig("127.0.0.1:0", "audit-secret")
	a.setHTTPAPIEnabled(true)
	if !a.httpAPI.running {
		t.Fatalf("HTTP API failed to start: %q", a.httpAPI.lastErr)
	}

	hasTrayPrefix := func(prefix string) bool {
		for _, it := range a.trayItems() {
			if strings.HasPrefix(it.Label, prefix) {
				return true
			}
		}
		return false
	}
	if !hasTrayPrefix("HTTP API: " + a.httpAPI.addr) {
		t.Fatalf("expected HTTP API item in tray menu when running")
	}

	// 1. Trigger a 401 unauthorized request and an authorized request with a secret body.
	resp, _ := getHTTP(t, "http://"+a.httpAPI.addr+"/v1/status", "wrong-token")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", resp.StatusCode)
	}
	secretPayload := "TOP_SECRET_USER_TEXT_MUST_NOT_BE_LOGGED"
	req, err := http.NewRequest(http.MethodPost, "http://"+a.httpAPI.addr+"/v1/transcribe",
		strings.NewReader(`{"text":"`+secretPayload+`","enhance":false}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer audit-secret")
	req.Header.Set("X-Client-Name", "my-coding-agent")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/transcribe: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("transcribe status = %d, want 200", resp.StatusCode)
	}

	// Drain posted UI updates cleanly.
	frames(tt)
	if len(a.httpAPI.requests) != 2 {
		t.Fatalf("expected 2 audited requests, got %d: %+v", len(a.httpAPI.requests), a.httpAPI.requests)
	}
	if a.httpAPI.requests[0].Path != "/v1/transcribe" || a.httpAPI.requests[0].Client != "my-coding-agent" || a.httpAPI.requests[0].AuthFailed {
		t.Fatalf("unexpected newest request event: %+v", a.httpAPI.requests[0])
	}
	if !a.httpAPI.requests[1].AuthFailed || a.httpAPI.requests[1].Status != http.StatusUnauthorized {
		t.Fatalf("unexpected 401 request event: %+v", a.httpAPI.requests[1])
	}

	// Verify persisted SQLite audit doc never stores any request text.
	rawDoc, ok, err := a.lib.store.Documents().Get(context.Background(), httpAPIRequestsDoc)
	if err != nil || !ok {
		t.Fatalf("expected persisted http_api_requests doc: ok=%v err=%v", ok, err)
	}
	if strings.Contains(string(rawDoc), secretPayload) || strings.Contains(string(rawDoc), "audit-secret") {
		t.Fatalf("audit doc leaked sensitive text or token: %s", string(rawDoc))
	}

	// Verify desktop notifications were posted for both the blocked 401 and the new client.
	notes, err := a.notes.List(context.Background())
	if err != nil {
		t.Fatalf("notes.List: %v", err)
	}
	var sawBlocked, sawClient bool
	for _, n := range notes {
		if strings.Contains(n.Title, "Blocked an unauthorised HTTP API request") {
			sawBlocked = true
		}
		if strings.Contains(n.Title, "my-coding-agent") && strings.Contains(n.Title, "called the HTTP API") {
			sawClient = true
		}
	}
	if !sawBlocked || !sawClient {
		t.Fatalf("expected notifications (blocked=%v, client=%v), got %+v", sawBlocked, sawClient, notes)
	}

	// Verify tray menu reflects request count and Privacy UI renders Last request + Request log modal.
	if !hasTrayPrefix("HTTP API: " + a.httpAPI.addr + " (2 requests)") {
		t.Fatalf("expected tray item to include request count")
	}
	openPrivacy(t, a, tt)
	tt.Scroll(float32(windowWidth)*0.6, 900, 0, 10000)
	frames(tt)
	if !has(tt, "Last request") || !has(tt, "Request log…") {
		t.Fatalf("missing Last request / Request log controls in Privacy settings: %q", firstTexts(tt))
	}
	a.settingsForm.httpAPILogOpen = true
	frames(tt)
	if !has(tt, "HTTP API request log") {
		t.Fatalf("expected HTTP API request log dialog to open")
	}

	// Simulate restart reload, then clear and verify empty.
	a.httpAPI.requests = nil
	a.loadHTTPAPIRequests()
	if len(a.httpAPI.requests) != 2 {
		t.Fatalf("expected 2 requests reloaded from SQLite, got %d", len(a.httpAPI.requests))
	}
	a.clearHTTPAPIRequests()
	if len(a.httpAPI.requests) != 0 {
		t.Fatalf("expected requests cleared, got %d", len(a.httpAPI.requests))
	}
	a.setHTTPAPIEnabled(false)
	if hasTrayPrefix("HTTP API:") {
		t.Fatalf("expected HTTP API tray item removed when stopped")
	}
}
