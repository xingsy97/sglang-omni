package httpapi

import (
	"bytes"
	"io"
	"net/http"
	"strings"

	"github.com/sgl-project/sglang-omni/Voxt/internal/fileasr"
)

// AllEndpoints lists the HTTP routes advertised by GET /v1/status.
var AllEndpoints = []string{
	"GET /v1/health",
	"GET /v1/status",
	"POST /v1/audio/transcriptions",
	"POST /v1/transcribe",
	"POST /v1/translate",
	"POST /v1/rewrite",
	"GET /v1/dictionary",
	"POST /v1/dictionary/import",
	"GET /v1/history/status",
	"GET /v1/history",
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("/v1/health", s.handleHealth)
	s.mux.HandleFunc("/v1/status", s.handleStatus)
	s.mux.HandleFunc("/v1/audio/transcriptions", s.handleAudioTranscriptions)
	s.mux.HandleFunc("/v1/transcribe", s.handleTranscribe)
	s.mux.HandleFunc("/v1/translate", s.handleTranslate)
	s.mux.HandleFunc("/v1/rewrite", s.handleRewrite)
	s.mux.HandleFunc("/v1/dictionary", s.handleDictionary)
	s.mux.HandleFunc("/v1/dictionary/import", s.handleDictionaryImport)
	s.mux.HandleFunc("/v1/history/status", s.handleHistoryStatus)
	s.mux.HandleFunc("/v1/history", s.handleHistory)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use GET")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use GET")
		return
	}
	var st Status
	if s.handlers.Status != nil {
		st = s.handlers.Status(r.Context())
	}
	if len(st.Endpoints) == 0 {
		st.Endpoints = AllEndpoints
	}
	writeJSON(w, http.StatusOK, st)
}

// handleAudioTranscriptions implements OpenAI Whisper-compatible
// POST /v1/audio/transcriptions plus optional Voxt enhancement flags.
func (s *Server) handleAudioTranscriptions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use POST")
		return
	}
	if s.handlers.Transcribe == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented", "transcription is not configured")
		return
	}
	pcm, fields, err := s.readAudioRequest(w, r)
	if err != nil {
		writeHandlerError(w, err)
		return
	}
	mode := strings.ToLower(strings.TrimSpace(fields["mode"]))
	format := strings.ToLower(strings.TrimSpace(fields["response_format"]))
	if format == "" {
		format = "json"
	}
	useDict := parseBoolDefault(fields["use_dictionary"], true)
	language := strings.TrimSpace(fields["language"])

	switch mode {
	case "translate":
		if s.handlers.Translate == nil {
			writeError(w, http.StatusNotImplemented, "not_implemented", "translation is not configured")
			return
		}
		res, err := s.handlers.Translate(r.Context(), TranslateRequest{
			PCM: pcm, Language: language, TargetLanguage: strings.TrimSpace(fields["target_lang"]), UseDictionary: useDict,
		})
		if err != nil {
			writeHandlerError(w, err)
			return
		}
		writeFormattedText(w, format, res.Text, res.Segments, res)
		return
	case "rewrite":
		if s.handlers.Rewrite == nil {
			writeError(w, http.StatusNotImplemented, "not_implemented", "rewrite is not configured")
			return
		}
		res, err := s.handlers.Rewrite(r.Context(), RewriteRequest{
			PCM: pcm, Instruction: strings.TrimSpace(fields["instruction"]),
			Text: fields["text"], Selection: fields["selection"],
			Language: language, UseDictionary: useDict,
		})
		if err != nil {
			writeHandlerError(w, err)
			return
		}
		writeFormattedText(w, format, res.Text, nil, res)
		return
	}

	enhance := parseBoolDefault(fields["enhance"], mode == "transcribe")
	res, err := s.handlers.Transcribe(r.Context(), TranscribeRequest{
		PCM: pcm, Language: language, Enhance: enhance, UseDictionary: useDict,
	})
	if err != nil {
		writeHandlerError(w, err)
		return
	}
	writeFormattedText(w, format, res.Text, res.Segments, res)
}

func writeFormattedText(w http.ResponseWriter, format, text string, segs []fileasr.Segment, verbose any) {
	switch format {
	case "text":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, text)
	case "srt":
		w.Header().Set("Content-Type", "application/x-subrip; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		var buf bytes.Buffer
		_ = fileasr.Write(&buf, segs, fileasr.FormatSRT)
		_, _ = w.Write(buf.Bytes())
	case "verbose_json":
		writeJSON(w, http.StatusOK, verbose)
	case "json":
		writeJSON(w, http.StatusOK, map[string]string{"text": text})
	default:
		writeError(w, http.StatusBadRequest, "invalid_format", "response_format must be json, verbose_json, text, or srt")
	}
}

func (s *Server) handleTranscribe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use POST")
		return
	}
	if s.handlers.Transcribe == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented", "transcription is not configured")
		return
	}
	var req TranscribeRequest
	if isJSONContent(r) {
		var body struct {
			Text          string `json:"text"`
			Language      string `json:"language"`
			Enhance       *bool  `json:"enhance"`
			UseDictionary *bool  `json:"use_dictionary"`
		}
		if err := readJSONBody(w, r, &body); err != nil {
			writeHandlerError(w, err)
			return
		}
		if strings.TrimSpace(body.Text) == "" {
			writeError(w, http.StatusBadRequest, "missing_input", "provide audio upload or non-empty text")
			return
		}
		req = TranscribeRequest{
			Text:          body.Text,
			Language:      strings.TrimSpace(body.Language),
			Enhance:       boolOr(body.Enhance, true),
			UseDictionary: boolOr(body.UseDictionary, true),
		}
	} else {
		pcm, fields, err := s.readAudioRequest(w, r)
		if err != nil {
			writeHandlerError(w, err)
			return
		}
		req = TranscribeRequest{
			PCM:           pcm,
			Language:      strings.TrimSpace(fields["language"]),
			Enhance:       parseBoolDefault(fields["enhance"], true),
			UseDictionary: parseBoolDefault(fields["use_dictionary"], true),
		}
	}
	res, err := s.handlers.Transcribe(r.Context(), req)
	if err != nil {
		writeHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleTranslate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use POST")
		return
	}
	if s.handlers.Translate == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented", "translation is not configured")
		return
	}
	var req TranslateRequest
	if isJSONContent(r) {
		var body struct {
			Text          string `json:"text"`
			Language      string `json:"language"`
			TargetLang    string `json:"target_lang"`
			UseDictionary *bool  `json:"use_dictionary"`
		}
		if err := readJSONBody(w, r, &body); err != nil {
			writeHandlerError(w, err)
			return
		}
		if strings.TrimSpace(body.Text) == "" {
			writeError(w, http.StatusBadRequest, "missing_input", "provide audio upload or non-empty text")
			return
		}
		req = TranslateRequest{
			Text:           body.Text,
			Language:       strings.TrimSpace(body.Language),
			TargetLanguage: strings.TrimSpace(body.TargetLang),
			UseDictionary:  boolOr(body.UseDictionary, true),
		}
	} else {
		pcm, fields, err := s.readAudioRequest(w, r)
		if err != nil {
			writeHandlerError(w, err)
			return
		}
		req = TranslateRequest{
			PCM:            pcm,
			Text:           fields["text"],
			Language:       strings.TrimSpace(fields["language"]),
			TargetLanguage: strings.TrimSpace(fields["target_lang"]),
			UseDictionary:  parseBoolDefault(fields["use_dictionary"], true),
		}
	}
	res, err := s.handlers.Translate(r.Context(), req)
	if err != nil {
		writeHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRewrite(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use POST")
		return
	}
	if s.handlers.Rewrite == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented", "rewrite is not configured")
		return
	}
	var req RewriteRequest
	if isJSONContent(r) {
		var body struct {
			Instruction   string `json:"instruction"`
			Text          string `json:"text"`
			Selection     string `json:"selection"`
			Language      string `json:"language"`
			UseDictionary *bool  `json:"use_dictionary"`
		}
		if err := readJSONBody(w, r, &body); err != nil {
			writeHandlerError(w, err)
			return
		}
		if strings.TrimSpace(body.Instruction) == "" {
			writeError(w, http.StatusBadRequest, "missing_instruction", "instruction is required")
			return
		}
		req = RewriteRequest{
			Instruction:   body.Instruction,
			Text:          body.Text,
			Selection:     body.Selection,
			Language:      strings.TrimSpace(body.Language),
			UseDictionary: boolOr(body.UseDictionary, true),
		}
	} else {
		pcm, fields, err := s.readAudioRequest(w, r)
		if err != nil {
			writeHandlerError(w, err)
			return
		}
		req = RewriteRequest{
			PCM:           pcm,
			Instruction:   strings.TrimSpace(fields["instruction"]),
			Text:          fields["text"],
			Selection:     fields["selection"],
			Language:      strings.TrimSpace(fields["language"]),
			UseDictionary: parseBoolDefault(fields["use_dictionary"], true),
		}
	}
	res, err := s.handlers.Rewrite(r.Context(), req)
	if err != nil {
		writeHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
