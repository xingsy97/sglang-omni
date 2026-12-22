// Package httpapi serves an opt-in HTTP API for Voxt so other programs on the
// same machine or on the network can call Voxt's speech recognition,
// dictionary-aware LLM cleanup/translation/rewrite pipeline, dictionary, and
// (when enabled in Privacy settings) history.
//
// Security model:
//   - Disabled unless explicitly configured with a listen address.
//   - Binding to a non-loopback address (for example 0.0.0.0:18765) requires a
//     non-empty Bearer / X-API-Key token unless AllowUnauthenticatedNetwork is
//     explicitly set.
//   - GET /v1/health is unauthenticated for liveness probes; every other route
//     enforces constant-time token comparison when Token is set.
//
// Imports: asr, dictapi, fileasr, historyapi, store.
package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/sgl-project/sglang-omni/Voxt/internal/dictapi"
	"github.com/sgl-project/sglang-omni/Voxt/internal/fileasr"
	"github.com/sgl-project/sglang-omni/Voxt/internal/historyapi"
	"github.com/sgl-project/sglang-omni/Voxt/internal/store"
)

// DefaultMaxAudioBytes bounds uploaded audio payloads (100 MiB).
const DefaultMaxAudioBytes int64 = 100 << 20

// DefaultMaxJSONBytes bounds JSON request bodies (4 MiB).
const DefaultMaxJSONBytes int64 = 4 << 20

// Config controls how the HTTP API binds and authenticates callers.
type Config struct {
	ListenAddr                  string
	Token                       string
	AllowUnauthenticatedNetwork bool
	MaxAudioBytes               int64
	CORSOrigin                  string
}

// Status describes the running Voxt instance and active models.
type Status struct {
	Version         string   `json:"version"`
	OS              string   `json:"os"`
	Arch            string   `json:"arch"`
	ASRModel        string   `json:"asr_model,omitempty"`
	ASRReady        bool     `json:"asr_ready"`
	LLMModel        string   `json:"llm_model,omitempty"`
	LLMReady        bool     `json:"llm_ready"`
	DictionaryTerms int      `json:"dictionary_terms"`
	HistoryAccess   bool     `json:"history_access"`
	Endpoints       []string `json:"endpoints"`
}

// TranscribeRequest asks Voxt to transcribe audio and/or run its cleanup pipeline.
type TranscribeRequest struct {
	PCM           []byte
	Text          string
	Language      string
	Enhance       bool
	UseDictionary bool
}

// TranscribeResult is the output of a transcription or cleanup run.
type TranscribeResult struct {
	Text       string            `json:"text"`
	Heard      string            `json:"heard"`
	Language   string            `json:"language,omitempty"`
	Enhanced   bool              `json:"enhanced"`
	DurationMS int64             `json:"duration_ms,omitempty"`
	ASRModel   string            `json:"asr_model,omitempty"`
	LLMModel   string            `json:"llm_model,omitempty"`
	Profile    string            `json:"profile,omitempty"`
	Segments   []fileasr.Segment `json:"segments,omitempty"`
}

// TranslateRequest asks Voxt to translate speech or text into TargetLanguage.
type TranslateRequest struct {
	PCM            []byte
	Text           string
	Language       string
	TargetLanguage string
	UseDictionary  bool
}

// TranslateResult is the output of a translation run.
type TranslateResult struct {
	Text           string            `json:"text"`
	Heard          string            `json:"heard,omitempty"`
	SourceText     string            `json:"source_text,omitempty"`
	TargetLanguage string            `json:"target_lang"`
	DurationMS     int64             `json:"duration_ms,omitempty"`
	ASRModel       string            `json:"asr_model,omitempty"`
	LLMModel       string            `json:"llm_model,omitempty"`
	Profile        string            `json:"profile,omitempty"`
	Segments       []fileasr.Segment `json:"segments,omitempty"`
}

// RewriteRequest asks Voxt to rewrite text or write from a spoken/typed instruction.
type RewriteRequest struct {
	PCM           []byte
	Instruction   string
	Text          string
	Selection     string
	Language      string
	UseDictionary bool
}

// RewriteResult is the output of a rewrite run.
type RewriteResult struct {
	Title       string `json:"title,omitempty"`
	Text        string `json:"text"`
	Instruction string `json:"instruction"`
	DurationMS  int64  `json:"duration_ms,omitempty"`
	ASRModel    string `json:"asr_model,omitempty"`
	LLMModel    string `json:"llm_model,omitempty"`
	Profile     string `json:"profile,omitempty"`
}

// APIError is an error carrying an HTTP status code and machine-readable code.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string { return e.Message }

// NewError constructs an APIError for handlers to return specific HTTP codes.
func NewError(status int, code, msg string) *APIError {
	return &APIError{Status: status, Code: code, Message: msg}
}

// RequestEvent records privacy-safe metadata about one HTTP API request.
// No audio, input text, or response body is ever included.
type RequestEvent struct {
	At         time.Time `json:"at"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	Status     int       `json:"status"`
	DurationMS int64     `json:"duration_ms"`
	RemoteIP   string    `json:"remote_ip"`
	Client     string    `json:"client,omitempty"`
	AuthFailed bool      `json:"auth_failed,omitempty"`
}

// Handlers connects the HTTP routes to Voxt's domain services.
type Handlers struct {
	Status           func(ctx context.Context) Status
	DecodeAudio      func(ctx context.Context, filename, contentType string, data []byte) ([]byte, error)
	Transcribe       func(ctx context.Context, req TranscribeRequest) (TranscribeResult, error)
	Translate        func(ctx context.Context, req TranslateRequest) (TranslateResult, error)
	Rewrite          func(ctx context.Context, req RewriteRequest) (RewriteResult, error)
	ListDictionary   func(ctx context.Context, query string) ([]store.Term, error)
	ImportDictionary func(ctx context.Context, name string, data []byte, dryRun bool) (dictapi.Result, error)
	HistoryStatus    func(ctx context.Context) (historyapi.Status, bool, error)
	HistoryExport    func(ctx context.Context, req historyapi.Request) ([]historyapi.Row, bool, error)
	Log              func(level, msg string)
	OnRequestStart   func(method, path, remoteIP string)
	OnRequestDone    func(ev RequestEvent)
}

// Server serves Voxt's HTTP API.
type Server struct {
	cfg      Config
	handlers Handlers
	mux      *http.ServeMux
}

// IsLoopbackAddr reports whether addr's host resolves to a local loopback interface.
func IsLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ValidateConfig checks listen address syntax and enforces authentication on
// non-loopback addresses.
func ValidateConfig(cfg Config) error {
	addr := strings.TrimSpace(cfg.ListenAddr)
	if addr == "" {
		return errors.New("httpapi: listen address is required")
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return fmt.Errorf("httpapi: invalid listen address %q: %w", addr, err)
	}
	if !IsLoopbackAddr(addr) && strings.TrimSpace(cfg.Token) == "" && !cfg.AllowUnauthenticatedNetwork {
		return fmt.Errorf("httpapi: refusing to bind %q without a token; set --token / VOXTNEW_HTTP_TOKEN (or AllowUnauthenticatedNetwork)", addr)
	}
	return nil
}

// New validates cfg and constructs a Server ready to handle HTTP requests.
func New(cfg Config, h Handlers) (*Server, error) {
	if err := ValidateConfig(cfg); err != nil {
		return nil, err
	}
	if cfg.MaxAudioBytes <= 0 {
		cfg.MaxAudioBytes = DefaultMaxAudioBytes
	}
	cfg.ListenAddr = strings.TrimSpace(cfg.ListenAddr)
	cfg.Token = strings.TrimSpace(cfg.Token)
	cfg.CORSOrigin = strings.TrimSpace(cfg.CORSOrigin)

	s := &Server{cfg: cfg, handlers: h, mux: http.NewServeMux()}
	s.registerRoutes()
	return s, nil
}

// Handler returns the root http.Handler with CORS and authentication middleware.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.CORSOrigin != "" {
			w.Header().Set("Access-Control-Allow-Origin", s.cfg.CORSOrigin)
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-API-Key")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		start := time.Now()
		remoteIP := remoteIPFromAddr(r.RemoteAddr)
		client := clientLabelFromRequest(r)
		isHealth := r.Method == http.MethodGet && r.URL.Path == "/v1/health"
		if !isHealth && s.handlers.OnRequestStart != nil {
			s.handlers.OnRequestStart(r.Method, r.URL.Path, remoteIP)
		}
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		authFailed := false
		if r.URL.Path != "/v1/health" && s.cfg.Token != "" && !s.authorized(r) {
			authFailed = true
			w.Header().Set("WWW-Authenticate", `Bearer realm="voxt"`)
			writeError(rec, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
		} else {
			s.mux.ServeHTTP(rec, r)
		}
		if (!isHealth || rec.status != http.StatusOK) && s.handlers.OnRequestDone != nil {
			s.handlers.OnRequestDone(RequestEvent{
				At:         start,
				Method:     r.Method,
				Path:       r.URL.Path,
				Status:     rec.status,
				DurationMS: time.Since(start).Milliseconds(),
				RemoteIP:   remoteIP,
				Client:     client,
				AuthFailed: authFailed,
			})
		}
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func remoteIPFromAddr(addr string) string {
	addr = strings.TrimSpace(addr)
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return strings.Trim(host, "[]")
	}
	return strings.Trim(addr, "[]")
}

// clientLabelFromRequest extracts a short, privacy-safe client identifier from
// X-Client-Name or the first product token of User-Agent.
func clientLabelFromRequest(r *http.Request) string {
	raw := strings.TrimSpace(r.Header.Get("X-Client-Name"))
	if raw == "" {
		ua := strings.TrimSpace(r.Header.Get("User-Agent"))
		if token, _, ok := strings.Cut(ua, " "); ok {
			raw = token
		} else {
			raw = ua
		}
	}
	raw = strings.Map(func(ch rune) rune {
		if ch < 0x20 || ch == 0x7f {
			return -1
		}
		return ch
	}, raw)
	raw = strings.TrimSpace(raw)
	if runes := []rune(raw); len(runes) > 48 {
		return string(runes[:48])
	}
	return raw
}

func (s *Server) authorized(r *http.Request) bool {
	var presented string
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		if prefix, rest, ok := strings.Cut(auth, " "); ok && strings.EqualFold(prefix, "Bearer") {
			presented = strings.TrimSpace(rest)
		}
	}
	if presented == "" {
		presented = strings.TrimSpace(r.Header.Get("X-API-Key"))
	}
	if len(presented) != len(s.cfg.Token) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(presented), []byte(s.cfg.Token)) == 1
}

// Serve serves HTTP requests on ln until ctx is cancelled, then shuts down
// gracefully within 5 seconds.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return <-errCh
	}
}

func (s *Server) logf(level, format string, args ...any) {
	if s.handlers.Log != nil {
		s.handlers.Log(level, fmt.Sprintf(format, args...))
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	type errBody struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	writeJSON(w, status, map[string]errBody{"error": {Code: code, Message: msg}})
}

func writeHandlerError(w http.ResponseWriter, err error) {
	var ae *APIError
	if errors.As(err, &ae) {
		status := ae.Status
		if status == 0 {
			status = http.StatusInternalServerError
		}
		code := ae.Code
		if code == "" {
			code = "error"
		}
		writeError(w, status, code, ae.Message)
		return
	}
	if errors.Is(err, context.Canceled) {
		writeError(w, 499, "cancelled", "request cancelled")
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		writeError(w, http.StatusGatewayTimeout, "timeout", err.Error())
		return
	}
	writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
}
