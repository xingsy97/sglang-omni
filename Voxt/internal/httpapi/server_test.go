package httpapi

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sgl-project/sglang-omni/Voxt/internal/asr"
	"github.com/sgl-project/sglang-omni/Voxt/internal/dictapi"
	"github.com/sgl-project/sglang-omni/Voxt/internal/fileasr"
	"github.com/sgl-project/sglang-omni/Voxt/internal/historyapi"
	"github.com/sgl-project/sglang-omni/Voxt/internal/store"
)

func makeStereo44kWAV(t *testing.T, frames int) []byte {
	t.Helper()
	const (
		rate     = 44100
		channels = 2
		bits     = 16
	)
	dataLen := frames * channels * (bits / 8)
	buf := bytes.NewBuffer(make([]byte, 0, 44+dataLen))
	buf.WriteString("RIFF")
	_ = binary.Write(buf, binary.LittleEndian, uint32(36+dataLen))
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(buf, binary.LittleEndian, uint16(channels))
	_ = binary.Write(buf, binary.LittleEndian, uint32(rate))
	_ = binary.Write(buf, binary.LittleEndian, uint32(rate*channels*(bits/8)))
	_ = binary.Write(buf, binary.LittleEndian, uint16(channels*(bits/8)))
	_ = binary.Write(buf, binary.LittleEndian, uint16(bits))
	buf.WriteString("data")
	_ = binary.Write(buf, binary.LittleEndian, uint32(dataLen))
	for i := 0; i < frames; i++ {
		sample := int16(1000)
		_ = binary.Write(buf, binary.LittleEndian, sample)
		_ = binary.Write(buf, binary.LittleEndian, sample)
	}
	return buf.Bytes()
}

func makeMono16kWAV(t *testing.T, samples int) []byte {
	t.Helper()
	pcm := make([]byte, samples*2)
	for i := 0; i < samples; i++ {
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(500))
	}
	return asr.WAV(pcm, 16000)
}

func newMultipartAudioReq(t *testing.T, url, field, filename string, audio []byte, fields map[string]string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("write field %s: %v", k, err)
		}
	}
	part, err := mw.CreateFormFile(field, filename)
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := part.Write(audio); err != nil {
		t.Fatalf("write audio: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, url, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func TestValidateConfigAndLoopback(t *testing.T) {
	loopbackAddrs := []string{"127.0.0.1:18765", "[::1]:18765", "localhost:18765"}
	for _, addr := range loopbackAddrs {
		if !IsLoopbackAddr(addr) {
			t.Fatalf("expected %q to be loopback", addr)
		}
		if err := ValidateConfig(Config{ListenAddr: addr}); err != nil {
			t.Fatalf("loopback addr %q should validate without token: %v", addr, err)
		}
	}

	nonLoopback := []string{"0.0.0.0:18765", ":18765", "192.168.1.20:18765", "[::]:18765"}
	for _, addr := range nonLoopback {
		if IsLoopbackAddr(addr) {
			t.Fatalf("expected %q to be non-loopback", addr)
		}
		if err := ValidateConfig(Config{ListenAddr: addr}); err == nil {
			t.Fatalf("non-loopback %q without token must be rejected", addr)
		}
		if err := ValidateConfig(Config{ListenAddr: addr, Token: "secret"}); err != nil {
			t.Fatalf("non-loopback %q with token should pass: %v", addr, err)
		}
		if err := ValidateConfig(Config{ListenAddr: addr, AllowUnauthenticatedNetwork: true}); err != nil {
			t.Fatalf("non-loopback %q with AllowUnauthenticatedNetwork should pass: %v", addr, err)
		}
	}

	if err := ValidateConfig(Config{ListenAddr: ""}); err == nil {
		t.Fatal("empty listen addr must fail")
	}
	if err := ValidateConfig(Config{ListenAddr: "bad-addr-without-port"}); err == nil {
		t.Fatal("invalid listen addr must fail")
	}
}

func TestDecodeAudioBytes(t *testing.T) {
	wav16 := makeMono16kWAV(t, 1600)
	pcm, err := DecodeAudioBytes(context.Background(), "clip.wav", "audio/wav", wav16, nil)
	if err != nil {
		t.Fatalf("decode 16k wav: %v", err)
	}
	if len(pcm) != 3200 {
		t.Fatalf("got %d bytes, want 3200", len(pcm))
	}

	// 44.1 kHz stereo WAV (~0.1s) should resample cleanly to ~1600 mono 16k samples.
	wav44 := makeStereo44kWAV(t, 4410)
	pcm44, err := DecodeAudioBytes(context.Background(), "stereo.wav", "audio/wav", wav44, nil)
	if err != nil {
		t.Fatalf("decode 44.1k stereo wav: %v", err)
	}
	if got := len(pcm44) / 2; got < 1550 || got > 1650 {
		t.Fatalf("resampled sample count = %d, want ~1600", got)
	}

	// Raw PCM16 passthrough.
	rawPCM := make([]byte, 320)
	outPCM, err := DecodeAudioBytes(context.Background(), "stream.pcm", "audio/pcm", rawPCM, nil)
	if err != nil || len(outPCM) != 320 {
		t.Fatalf("raw pcm decode failed: len=%d err=%v", len(outPCM), err)
	}

	// Unsupported format delegates to fallback.
	fallbackCalled := false
	fbOut, err := DecodeAudioBytes(context.Background(), "note.m4a", "audio/mp4", []byte("fake-m4a"),
		func(_ context.Context, filename, contentType string, data []byte) ([]byte, error) {
			fallbackCalled = true
			if filename != "note.m4a" || len(data) != 8 {
				t.Fatalf("unexpected fallback args: %q %q %d", filename, contentType, len(data))
			}
			return []byte{1, 2, 3, 4}, nil
		})
	if err != nil || !fallbackCalled || len(fbOut) != 4 {
		t.Fatalf("fallback failed: called=%v len=%d err=%v", fallbackCalled, len(fbOut), err)
	}

	// Unsupported format without fallback returns 400 APIError.
	_, err = DecodeAudioBytes(context.Background(), "note.mp3", "audio/mpeg", []byte("fake-mp3"), nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
		t.Fatalf("expected 400 APIError, got %v", err)
	}
}

func TestAuthAndCORS(t *testing.T) {
	srv, err := New(Config{
		ListenAddr: "127.0.0.1:0",
		Token:      "super-secret-token",
		CORSOrigin: "https://client.example",
	}, Handlers{
		Status: func(context.Context) Status {
			return Status{Version: "test-1.0", OS: "linux", Arch: "amd64", ASRReady: true}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h := srv.Handler()

	// Health endpoint bypasses auth.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/health", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("health status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://client.example" {
		t.Fatalf("CORS header = %q", got)
	}

	// CORS preflight bypasses auth.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodOptions, "/v1/transcribe", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", rec.Code)
	}

	// Missing auth -> 401.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	if rec.Code != http.StatusUnauthorized || !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Bearer") {
		t.Fatalf("unauth status = %d, www-auth=%q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}

	// Wrong auth -> 401.
	req := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong bearer status = %d, want 401", rec.Code)
	}

	// Valid Bearer -> 200.
	req = httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	req.Header.Set("Authorization", "Bearer super-secret-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid bearer status = %d, want 200", rec.Code)
	}

	// Valid X-API-Key -> 200.
	req = httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	req.Header.Set("X-API-Key", "super-secret-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid X-API-Key status = %d, want 200", rec.Code)
	}
}

func TestAudioTranscriptionsOpenAICompat(t *testing.T) {
	var lastTranscribe TranscribeRequest
	var lastTranslate TranslateRequest
	var lastRewrite RewriteRequest

	srv, err := New(Config{ListenAddr: "127.0.0.1:0", MaxAudioBytes: 64 << 10}, Handlers{
		Transcribe: func(_ context.Context, req TranscribeRequest) (TranscribeResult, error) {
			lastTranscribe = req
			return TranscribeResult{
				Text:       "SGLang Omni works cleanly.",
				Heard:      "sglang omni works cleanly",
				Language:   "en",
				DurationMS: 1200,
				Enhanced:   req.Enhance,
				Segments:   []fileasr.Segment{{Start: 0, End: 1200 * time.Millisecond, Text: "SGLang Omni works cleanly."}},
			}, nil
		},
		Translate: func(_ context.Context, req TranslateRequest) (TranslateResult, error) {
			lastTranslate = req
			return TranslateResult{Text: "SGLang Omni 运行顺畅。", TargetLanguage: req.TargetLanguage}, nil
		},
		Rewrite: func(_ context.Context, req RewriteRequest) (RewriteResult, error) {
			lastRewrite = req
			return RewriteResult{Text: "Rewritten output", Instruction: "make it crisp"}, nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h := srv.Handler()
	wav := makeMono16kWAV(t, 1600)

	// 1) Default JSON response + enhance=true.
	req := newMultipartAudioReq(t, "/v1/audio/transcriptions", "file", "test.wav", wav, map[string]string{
		"model":    "voxt",
		"language": "en",
		"enhance":  "true",
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("json transcription status=%d body=%s", rec.Code, rec.Body.String())
	}
	var jsonResp map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &jsonResp); err != nil || jsonResp["text"] != "SGLang Omni works cleanly." {
		t.Fatalf("unexpected json response: %v %s", err, rec.Body.String())
	}
	if !lastTranscribe.Enhance || lastTranscribe.Language != "en" || !lastTranscribe.UseDictionary {
		t.Fatalf("unexpected transcribe req: %+v", lastTranscribe)
	}

	// 2) response_format=text, srt, verbose_json.
	for _, tc := range []struct {
		format string
		expect string
	}{
		{"text", "SGLang Omni works cleanly."},
		{"srt", "00:00:00,000 --> 00:00:01,200"},
		{"verbose_json", `"enhanced":true`},
	} {
		req := newMultipartAudioReq(t, "/v1/audio/transcriptions", "file", "test.wav", wav, map[string]string{
			"response_format": tc.format,
			"enhance":         "true",
		})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), tc.expect) {
			t.Fatalf("format=%s status=%d body=%s", tc.format, rec.Code, rec.Body.String())
		}
	}

	// 3) Invalid response_format -> 400.
	req = newMultipartAudioReq(t, "/v1/audio/transcriptions", "file", "test.wav", wav, map[string]string{
		"response_format": "xml",
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid format status=%d, want 400", rec.Code)
	}

	// 4) Raw binary audio/wav body with mode=translate.
	req = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions?mode=translate&target_lang=Chinese", bytes.NewReader(wav))
	req.Header.Set("Content-Type", "audio/wav")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "SGLang Omni 运行顺畅。") {
		t.Fatalf("translate via openai route failed: %d %s", rec.Code, rec.Body.String())
	}
	if lastTranslate.TargetLanguage != "Chinese" {
		t.Fatalf("target lang = %q", lastTranslate.TargetLanguage)
	}

	// 5) mode=rewrite with selection.
	req = newMultipartAudioReq(t, "/v1/audio/transcriptions", "file", "cmd.wav", wav, map[string]string{
		"mode":      "rewrite",
		"selection": "draft text",
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Rewritten output") || lastRewrite.Selection != "draft text" {
		t.Fatalf("rewrite via openai route failed: %d %s req=%+v", rec.Code, rec.Body.String(), lastRewrite)
	}

	// 6) Oversized body -> 413.
	big := bytes.Repeat([]byte{1}, 70<<10)
	req = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", bytes.NewReader(big))
	req.Header.Set("Content-Type", "audio/wav")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status=%d, want 413", rec.Code)
	}
}

func TestNativePipelineDictionaryAndHistoryRoutes(t *testing.T) {
	historyEnabled := false
	srv, err := New(Config{ListenAddr: "127.0.0.1:0"}, Handlers{
		Transcribe: func(_ context.Context, req TranscribeRequest) (TranscribeResult, error) {
			return TranscribeResult{Text: "cleaned", Heard: "raw", Enhanced: req.Enhance}, nil
		},
		Translate: func(_ context.Context, req TranslateRequest) (TranslateResult, error) {
			return TranslateResult{Text: "translated:" + req.Text, TargetLanguage: req.TargetLanguage}, nil
		},
		Rewrite: func(_ context.Context, req RewriteRequest) (RewriteResult, error) {
			return RewriteResult{Text: "rewritten:" + req.Instruction + "|" + req.Selection, Instruction: req.Instruction}, nil
		},
		ListDictionary: func(_ context.Context, q string) ([]store.Term, error) {
			return []store.Term{{Term: "Voxt", Note: q, Enabled: true}}, nil
		},
		ImportDictionary: func(_ context.Context, name string, data []byte, dryRun bool) (dictapi.Result, error) {
			if len(data) == 0 || name == "" {
				return dictapi.Result{}, errors.New("empty")
			}
			return dictapi.Result{Added: 2, DryRun: dryRun}, nil
		},
		HistoryStatus: func(context.Context) (historyapi.Status, bool, error) {
			return historyapi.Status{Schema: 1, KeepHistory: true, Entries: 1}, historyEnabled, nil
		},
		HistoryExport: func(_ context.Context, _ historyapi.Request) ([]historyapi.Row, bool, error) {
			if !historyEnabled {
				return nil, false, nil
			}
			return []historyapi.Row{{
				ID:        "h1",
				CreatedAt: time.Date(2026, 4, 15, 10, 0, 0, 0, time.UTC),
				Kind:      store.KindTranscribe,
				Text:      "hello world",
			}}, true, nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h := srv.Handler()

	// POST /v1/transcribe defaults to enhance=true.
	req := newMultipartAudioReq(t, "/v1/transcribe", "file", "a.wav", makeMono16kWAV(t, 800), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"enhanced":true`) {
		t.Fatalf("/v1/transcribe failed: %d %s", rec.Code, rec.Body.String())
	}

	// Wrong HTTP method -> 405.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/transcribe", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /v1/transcribe = %d, want 405", rec.Code)
	}

	// POST /v1/translate JSON.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/translate", strings.NewReader(`{"text":"hello","target_lang":"Japanese"}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"translated:hello"`) {
		t.Fatalf("/v1/translate failed: %d %s", rec.Code, rec.Body.String())
	}

	// POST /v1/rewrite JSON.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/rewrite", strings.NewReader(`{"instruction":"shorten","selection":"very long draft"}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"rewritten:shorten|very long draft"`) {
		t.Fatalf("/v1/rewrite failed: %d %s", rec.Code, rec.Body.String())
	}

	// Dictionary list & import (JSON content + dry_run).
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/dictionary?q=vox", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"Term":"Voxt"`) {
		t.Fatalf("/v1/dictionary failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/dictionary/import", strings.NewReader(`{"name":"terms.txt","content":"CUDA\nWayland\n","dry_run":true}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"added":2`) || !strings.Contains(rec.Body.String(), `"dry_run":true`) {
		t.Fatalf("/v1/dictionary/import failed: %d %s", rec.Code, rec.Body.String())
	}

	// History disabled -> 403.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/history", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("disabled history = %d, want 403", rec.Code)
	}

	// History enabled -> json / jsonl / md all succeed.
	historyEnabled = true
	for _, format := range []string{"json", "jsonl", "md"} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/history?format="+format+"&day=2026-04-15", nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "hello world") {
			t.Fatalf("history format=%s failed: %d %s", format, rec.Code, rec.Body.String())
		}
	}

	// Invalid history range -> 400.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/history?day=not-a-date", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad day status = %d, want 400", rec.Code)
	}
}

func TestServeGracefulShutdown(t *testing.T) {
	srv, err := New(Config{ListenAddr: "127.0.0.1:0"}, Handlers{
		Status: func(context.Context) Status {
			return Status{Version: "test", ASRReady: true}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()

	resp, err := http.Get("http://" + ln.Addr().String() + "/v1/health")
	if err != nil {
		t.Fatalf("GET /v1/health: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health status = %d", resp.StatusCode)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not shut down in time")
	}
}

func TestRequestAuditHooksMetadataOnly(t *testing.T) {
	var starts int
	var events []RequestEvent
	srv, err := New(Config{ListenAddr: "127.0.0.1:0", Token: "secret-tok"}, Handlers{
		Status: func(context.Context) Status {
			return Status{Version: "test"}
		},
		OnRequestStart: func(_, _, _ string) { starts++ },
		OnRequestDone:  func(ev RequestEvent) { events = append(events, ev) },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h := srv.Handler()

	// GET /v1/health 200 probes should not spam the request log.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/health", nil))
	if rec.Code != http.StatusOK || starts != 0 || len(events) != 0 {
		t.Fatalf("health probe audited unexpectedly: code=%d starts=%d events=%d", rec.Code, starts, len(events))
	}

	// Unauthorized request -> recorded with AuthFailed=true and sanitized client.
	req := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	req.RemoteAddr = "192.168.1.99:54321"
	req.Header.Set("User-Agent", "curl/8.7.1 extra info")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", rec.Code)
	}

	// Authorized request with X-Client-Name -> recorded with status 200.
	req = httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	req.RemoteAddr = "127.0.0.1:43210"
	req.Header.Set("Authorization", "Bearer secret-tok")
	req.Header.Set("X-Client-Name", "claude-code")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("auth status = %d, want 200", rec.Code)
	}

	if starts != 2 || len(events) != 2 {
		t.Fatalf("starts=%d events=%d, want 2/2", starts, len(events))
	}
	if !events[0].AuthFailed || events[0].Status != http.StatusUnauthorized || events[0].RemoteIP != "192.168.1.99" || events[0].Client != "curl/8.7.1" {
		t.Fatalf("unexpected 401 event: %+v", events[0])
	}
	if events[1].AuthFailed || events[1].Status != http.StatusOK || events[1].RemoteIP != "127.0.0.1" || events[1].Client != "claude-code" {
		t.Fatalf("unexpected 200 event: %+v", events[1])
	}
}
