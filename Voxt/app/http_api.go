package main

// Opt-in HTTP API server for Voxt (docs/http-api.md): disabled by default,
// enabled either via VOXTNEW_HTTP_LISTEN / --http-listen while running the GUI
// app, or via `Voxt serve` for headless operation.

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/sgl-project/sglang-omni/Voxt/internal/core"
	"github.com/sgl-project/sglang-omni/Voxt/internal/historyapi"
	"github.com/sgl-project/sglang-omni/Voxt/internal/hotkey"
	"github.com/sgl-project/sglang-omni/Voxt/internal/httpapi"
	"github.com/sgl-project/sglang-omni/Voxt/internal/local"
	"github.com/sgl-project/sglang-omni/Voxt/internal/store"
)

const httpAPISource = "httpapi"

type httpAPIState struct {
	httpAPI struct {
		ln           net.Listener
		addr         string
		token        string
		running      bool
		lastErr      string
		envOverride  bool
		inFlight     int
		requests     []httpapi.RequestEvent
		auditMu      sync.Mutex
		lastAuthWarn map[string]time.Time
		stop         context.CancelFunc
		done         chan struct{}
	}
}

// httpAPIConfigFromEnvAndArgs reads opt-in HTTP API configuration from
// environment variables and command-line flags (--http-listen, --http-token,
// --http-cors-origin, --http-allow-unauth). Flags win over env vars.
func httpAPIConfigFromEnvAndArgs(args []string) (httpapi.Config, bool) {
	cfg := httpapi.Config{
		ListenAddr: strings.TrimSpace(os.Getenv("VOXTNEW_HTTP_LISTEN")),
		Token:      strings.TrimSpace(os.Getenv("VOXTNEW_HTTP_TOKEN")),
		CORSOrigin: strings.TrimSpace(os.Getenv("VOXTNEW_HTTP_CORS_ORIGIN")),
	}
	if v := strings.TrimSpace(os.Getenv("VOXTNEW_HTTP_ALLOW_UNAUTH")); v != "" {
		cfg.AllowUnauthenticatedNetwork, _ = strconv.ParseBool(v)
	}
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--http-listen" && i+1 < len(args):
			i++
			cfg.ListenAddr = strings.TrimSpace(args[i])
		case strings.HasPrefix(a, "--http-listen="):
			cfg.ListenAddr = strings.TrimSpace(strings.TrimPrefix(a, "--http-listen="))
		case a == "--http-token" && i+1 < len(args):
			i++
			cfg.Token = strings.TrimSpace(args[i])
		case strings.HasPrefix(a, "--http-token="):
			cfg.Token = strings.TrimSpace(strings.TrimPrefix(a, "--http-token="))
		case a == "--http-cors-origin" && i+1 < len(args):
			i++
			cfg.CORSOrigin = strings.TrimSpace(args[i])
		case strings.HasPrefix(a, "--http-cors-origin="):
			cfg.CORSOrigin = strings.TrimSpace(strings.TrimPrefix(a, "--http-cors-origin="))
		case a == "--http-allow-unauth":
			cfg.AllowUnauthenticatedNetwork = true
		}
	}
	return cfg, cfg.ListenAddr != ""
}

// openHTTPAPI starts the opt-in HTTP API from CLI flags / environment variables
// (highest priority) or from saved Settings → Privacy → HTTP API preferences.
func (a *app) openHTTPAPI() {
	a.loadHTTPAPIRequests()
	if cfg, enabled := httpAPIConfigFromEnvAndArgs(os.Args[1:]); enabled {
		a.httpAPI.envOverride = true
		if _, err := a.startHTTPAPI(cfg); err != nil {
			a.httpAPI.lastErr = err.Error()
			log.Printf("http api: %v", err)
			a.logs.Append(core.LogEntry{Time: time.Now(), Level: core.SeverityWarning, Source: httpAPISource, Message: err.Error()})
		}
		return
	}
	a.reconcileHTTPAPI()
}

// reconcileHTTPAPI applies the saved Privacy.HTTPAPI preference live: stops any
// running listener and starts a new one when Enabled is true.
func (a *app) reconcileHTTPAPI() error {
	if a.httpAPI.envOverride {
		return nil
	}
	a.closeHTTPAPI()
	pref := a.prefs.Privacy.HTTPAPI
	if !pref.Enabled {
		a.httpAPI.lastErr = ""
		return nil
	}
	cfg := httpapi.Config{
		ListenAddr: strings.TrimSpace(pref.ListenOrDefault()),
		Token:      strings.TrimSpace(pref.Token),
		CORSOrigin: strings.TrimSpace(pref.CORSOrigin),
	}
	if _, err := a.startHTTPAPI(cfg); err != nil {
		a.httpAPI.lastErr = err.Error()
		log.Printf("http api: %v", err)
		a.logs.Append(core.LogEntry{Time: time.Now(), Level: core.SeverityWarning, Source: httpAPISource, Message: err.Error()})
		return err
	}
	a.httpAPI.lastErr = ""
	return nil
}

// startHTTPAPI validates cfg, binds the TCP listener, and serves until closed.
func (a *app) startHTTPAPI(cfg httpapi.Config) (string, error) {
	srv, err := httpapi.New(cfg, a.httpHandlers())
	if err != nil {
		return "", err
	}
	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return "", fmt.Errorf("listen %s: %w", cfg.ListenAddr, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := srv.Serve(ctx, ln); err != nil {
			log.Printf("http api: %v", err)
		}
	}()
	a.httpAPI.ln = ln
	a.httpAPI.addr = ln.Addr().String()
	a.httpAPI.token = strings.TrimSpace(cfg.Token)
	a.httpAPI.running = true
	a.httpAPI.lastErr = ""
	a.httpAPI.stop = cancel
	a.httpAPI.done = done
	msg := fmt.Sprintf("HTTP API listening on http://%s (auth=%v)", a.httpAPI.addr, cfg.Token != "")
	log.Printf("http api: %s", msg)
	a.logs.Append(core.LogEntry{Time: time.Now(), Level: core.SeverityInfo, Source: httpAPISource, Message: msg})
	a.buildTrayMenu()
	return a.httpAPI.addr, nil
}

// closeHTTPAPI stops the HTTP API cleanly on quit.
func (a *app) closeHTTPAPI() {
	if a.httpAPI.stop == nil {
		return
	}
	done := a.httpAPI.done
	a.httpAPI.stop()
	a.httpAPI.stop = nil
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			if a.httpAPI.ln != nil {
				_ = a.httpAPI.ln.Close()
			}
		}
	}
	a.httpAPI.ln = nil
	a.httpAPI.addr = ""
	a.httpAPI.token = ""
	a.httpAPI.auditMu.Lock()
	a.httpAPI.inFlight = 0
	a.httpAPI.auditMu.Unlock()
	a.httpAPI.running = false
	a.buildTrayMenu()
}

func (a *app) httpHandlers() httpapi.Handlers {
	return httpapi.Handlers{
		Status:           a.httpStatus,
		DecodeAudio:      a.httpDecodeAudio,
		Transcribe:       a.httpTranscribe,
		Translate:        a.httpTranslate,
		Rewrite:          a.httpRewrite,
		ListDictionary:   a.httpListDictionary,
		ImportDictionary: a.importForCommand,
		HistoryStatus:    a.httpHistoryStatus,
		HistoryExport:    a.httpHistoryExport,
		Log: func(level, msg string) {
			a.logs.Append(core.LogEntry{Time: time.Now(), Level: core.Severity(level), Source: httpAPISource, Message: msg})
		},
		OnRequestStart: a.onHTTPAPIRequestStart,
		OnRequestDone:  a.onHTTPAPIRequestDone,
	}
}

func (a *app) httpStatus(ctx context.Context) httpapi.Status {
	type snap struct {
		asrID, llmID  string
		asrOK, llmOK  bool
		historyAccess bool
	}
	ch := make(chan snap, 1)
	a.post(func() {
		am, aok := a.featureModel(local.ASR, hotkey.Transcribe)
		lm, lok := a.featureModel(local.LLM, hotkey.Transcribe)
		ch <- snap{
			asrID: am.ID, asrOK: aok,
			llmID: lm.ID, llmOK: lok,
			historyAccess: a.prefs.Privacy.HistoryAccess,
		}
	})
	var s snap
	select {
	case s = <-ch:
	case <-ctx.Done():
	}
	termsCount := 0
	if a.lib != nil && a.lib.store != nil {
		if terms, err := a.lib.store.Dictionary().List(ctx, ""); err == nil {
			termsCount = len(terms)
		}
	}
	return httpapi.Status{
		Version:         mygo.App.Version(),
		OS:              runtime.GOOS,
		Arch:            runtime.GOARCH,
		ASRModel:        s.asrID,
		ASRReady:        s.asrOK,
		LLMModel:        s.llmID,
		LLMReady:        s.llmOK,
		DictionaryTerms: termsCount,
		HistoryAccess:   s.historyAccess,
		Endpoints:       httpapi.AllEndpoints,
	}
}

// httpDecodeAudio writes non-WAV payloads to a temporary file and uses Voxt's
// platform audio decoder (afconvert on macOS, ffmpeg on Linux/other).
func (a *app) httpDecodeAudio(_ context.Context, filename, _ string, data []byte) ([]byte, error) {
	ext := filepath.Ext(strings.TrimSpace(filename))
	if ext == "" {
		ext = ".audio"
	}
	dir, err := os.MkdirTemp("", "voxt-http-audio-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	p := filepath.Join(dir, "upload"+ext)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		return nil, err
	}
	return decodeAudio(p)
}

func (a *app) httpListDictionary(ctx context.Context, query string) ([]store.Term, error) {
	terms, err := a.lib.store.Dictionary().List(ctx, query)
	if err != nil {
		return nil, err
	}
	if terms == nil {
		return []store.Term{}, nil
	}
	return terms, nil
}

func (a *app) httpHistoryPolicy(ctx context.Context) (historyapi.Policy, bool, error) {
	type pol struct {
		p       historyapi.Policy
		allowed bool
	}
	ch := make(chan pol, 1)
	a.post(func() {
		privacy := a.prefs.Privacy
		days := a.prefs.History.Days()
		if a.prefs.History.CleanupOff {
			days = 0
		}
		ch <- pol{
			p:       historyapi.Policy{Selection: privacy.HistorySelection, KeepHistory: privacy.KeepHistory, KeepDays: days},
			allowed: privacy.HistoryAccess,
		}
	})
	select {
	case out := <-ch:
		return out.p, out.allowed, nil
	case <-ctx.Done():
		return historyapi.Policy{}, false, ctx.Err()
	}
}

func (a *app) httpHistoryStatus(ctx context.Context) (historyapi.Status, bool, error) {
	pol, allowed, err := a.httpHistoryPolicy(ctx)
	if err != nil || !allowed {
		return historyapi.Status{}, allowed, err
	}
	h := a.lib.store.History()
	st := historyapi.Status{Schema: 1, KeepHistory: pol.KeepHistory, KeepDays: pol.KeepDays}
	q := store.HistoryQuery{Finished: true}
	if st.Entries, err = h.Count(ctx, q); err != nil {
		return historyapi.Status{}, true, err
	}
	q.Oldest, q.Limit = true, 1
	first, err := h.List(ctx, q)
	if err != nil {
		return historyapi.Status{}, true, err
	}
	if len(first) > 0 {
		st.Oldest = first[0].CreatedAt.Local()
	}
	return st, true, nil
}

func (a *app) httpHistoryExport(ctx context.Context, req historyapi.Request) ([]historyapi.Row, bool, error) {
	pol, allowed, err := a.httpHistoryPolicy(ctx)
	if err != nil || !allowed {
		return nil, allowed, err
	}
	q := store.HistoryQuery{Kind: store.Kind(req.Kind)}
	if req.Since != 0 {
		q.After = time.UnixMilli(req.Since)
	}
	if req.Until != 0 {
		q.Before = time.UnixMilli(req.Until)
	}
	rows := []historyapi.Row{}
	err = historyapi.Walk(ctx, a.lib.store.History(), q, func() bool { return pol.Selection }, func(r historyapi.Row) error {
		rows = append(rows, r)
		return nil
	})
	if err != nil {
		return nil, true, err
	}
	if a.lib != nil && a.lib.store != nil {
		audit := a.historyAudit(a.lib.store.Documents())
		audit(historyapi.Read{
			At:      time.Now(),
			Op:      historyapi.OpExport,
			As:      req.As,
			Program: "http-api",
			Count:   len(rows),
		})
	}
	return rows, true, nil
}

func httpNoModelErr(kind string) error {
	return httpapi.NewError(http.StatusServiceUnavailable, "model_unavailable",
		fmt.Sprintf("no %s model is configured in Voxt", kind))
}
