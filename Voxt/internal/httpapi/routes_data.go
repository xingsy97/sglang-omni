package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sgl-project/sglang-omni/Voxt/internal/dictapi"
	"github.com/sgl-project/sglang-omni/Voxt/internal/historyapi"
)

func (s *Server) handleDictionary(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use GET")
		return
	}
	if s.handlers.ListDictionary == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented", "dictionary listing is not configured")
		return
	}
	terms, err := s.handlers.ListDictionary(r.Context(), strings.TrimSpace(r.URL.Query().Get("q")))
	if err != nil {
		writeHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"terms": terms, "total": len(terms)})
}

func (s *Server) handleDictionaryImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use POST")
		return
	}
	if s.handlers.ImportDictionary == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented", "dictionary import is not configured")
		return
	}
	var (
		name   string
		data   []byte
		dryRun bool
	)
	if isJSONContent(r) {
		var body struct {
			Name    string `json:"name"`
			Content string `json:"content"`
			DryRun  bool   `json:"dry_run"`
		}
		if err := readJSONBody(w, r, &body); err != nil {
			writeHandlerError(w, err)
			return
		}
		name, data, dryRun = strings.TrimSpace(body.Name), []byte(body.Content), body.DryRun
	} else {
		r.Body = http.MaxBytesReader(w, r.Body, dictapi.MaxBytes+64*1024)
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			writeHandlerError(w, mapBodyErr(err))
			return
		}
		f, fh, err := r.FormFile("file")
		if err != nil {
			writeError(w, http.StatusBadRequest, "missing_file", "multipart form requires file field")
			return
		}
		defer f.Close()
		raw, err := io.ReadAll(io.LimitReader(f, dictapi.MaxBytes+1))
		if err != nil {
			writeHandlerError(w, err)
			return
		}
		name = fh.Filename
		data = raw
		dryRun = parseBoolDefault(r.FormValue("dry_run"), false)
	}
	if len(data) == 0 {
		writeError(w, http.StatusBadRequest, "empty_import", "dictionary content is empty")
		return
	}
	if len(data) > dictapi.MaxBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "too_large", "dictionary file exceeds 8 MB limit")
		return
	}
	if name == "" {
		name = "terms.txt"
	}
	res, err := s.handlers.ImportDictionary(r.Context(), name, data, dryRun)
	if err != nil {
		writeHandlerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleHistoryStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use GET")
		return
	}
	if s.handlers.HistoryStatus == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented", "history status is not configured")
		return
	}
	st, allowed, err := s.handlers.HistoryStatus(r.Context())
	if err != nil {
		writeHandlerError(w, err)
		return
	}
	if !allowed {
		writeError(w, http.StatusForbidden, "history_access_disabled", "history access is disabled in Voxt Privacy settings")
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use GET")
		return
	}
	if s.handlers.HistoryExport == nil {
		writeError(w, http.StatusNotImplemented, "not_implemented", "history export is not configured")
		return
	}
	q := r.URL.Query()
	since, until, err := parseHistoryRange(q.Get("day"), q.Get("since"), q.Get("until"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_range", err.Error())
		return
	}
	req := historyapi.Request{
		Kind:  strings.TrimSpace(q.Get("kind")),
		As:    strings.TrimSpace(q.Get("as")),
	}
	if !since.IsZero() {
		req.Since = since.UnixMilli()
	}
	if !until.IsZero() {
		req.Until = until.UnixMilli()
	}
	if req.As == "" {
		req.As = "http-api"
	}
	rows, allowed, err := s.handlers.HistoryExport(r.Context(), req)
	if err != nil {
		writeHandlerError(w, err)
		return
	}
	if !allowed {
		writeError(w, http.StatusForbidden, "history_access_disabled", "history access is disabled in Voxt Privacy settings")
		return
	}
	format := strings.ToLower(strings.TrimSpace(q.Get("format")))
	switch format {
	case "", "json":
		writeJSON(w, http.StatusOK, map[string]any{"entries": rows, "count": len(rows)})
	case historyapi.FormatJSONL, historyapi.FormatMarkdown:
		var buf bytes.Buffer
		rd := historyapi.NewRenderer(&buf, format)
		for _, row := range rows {
			if err := rd.Row(row); err != nil {
				writeHandlerError(w, err)
				return
			}
		}
		ct := "application/x-ndjson; charset=utf-8"
		if format == historyapi.FormatMarkdown {
			ct = "text/markdown; charset=utf-8"
		}
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(buf.Bytes())
	default:
		writeError(w, http.StatusBadRequest, "invalid_format", "format must be json, jsonl, or md")
	}
}

func (s *Server) readAudioRequest(w http.ResponseWriter, r *http.Request) ([]byte, map[string]string, error) {
	fields := map[string]string{}
	for k, vals := range r.URL.Query() {
		if len(vals) > 0 {
			fields[k] = vals[0]
		}
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxAudioBytes)
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mt == "multipart/form-data" {
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			return nil, nil, mapBodyErr(err)
		}
		if r.MultipartForm != nil {
			for k, vals := range r.MultipartForm.Value {
				if len(vals) > 0 {
					fields[k] = vals[0]
				}
			}
		}
		f, fh, err := r.FormFile("file")
		if err != nil {
			return nil, nil, NewError(http.StatusBadRequest, "missing_file", "multipart request requires a file field")
		}
		defer f.Close()
		raw, err := io.ReadAll(f)
		if err != nil {
			return nil, nil, mapBodyErr(err)
		}
		pcm, err := DecodeAudioBytes(r.Context(), fh.Filename, fh.Header.Get("Content-Type"), raw, s.handlers.DecodeAudio)
		return pcm, fields, err
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, nil, mapBodyErr(err)
	}
	pcm, err := DecodeAudioBytes(r.Context(), fields["filename"], r.Header.Get("Content-Type"), raw, s.handlers.DecodeAudio)
	return pcm, fields, err
}

func readJSONBody(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, DefaultMaxJSONBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return mapBodyErr(err)
	}
	return nil
}

func mapBodyErr(err error) error {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		return NewError(http.StatusRequestEntityTooLarge, "too_large", "request body exceeds maximum allowed size")
	}
	return NewError(http.StatusBadRequest, "invalid_request", err.Error())
}

func isJSONContent(r *http.Request) bool {
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return mt == "application/json"
}

func parseBoolDefault(raw string, def bool) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return def
	}
	return v
}

func boolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

func parseHistoryRange(day, sinceRaw, untilRaw string) (time.Time, time.Time, error) {
	day = strings.TrimSpace(day)
	sinceRaw = strings.TrimSpace(sinceRaw)
	untilRaw = strings.TrimSpace(untilRaw)
	if day != "" {
		if sinceRaw != "" || untilRaw != "" {
			return time.Time{}, time.Time{}, errors.New("day cannot be combined with since or until")
		}
		d, err := time.ParseInLocation("2006-01-02", day, time.Local)
		if err != nil {
			return time.Time{}, time.Time{}, errors.New("day must be YYYY-MM-DD")
		}
		return d, d.AddDate(0, 0, 1), nil
	}
	if sinceRaw == "" {
		if untilRaw != "" {
			return time.Time{}, time.Time{}, errors.New("until requires since")
		}
		return time.Time{}, time.Time{}, nil
	}
	since, err := parseTimestamp(sinceRaw)
	if err != nil {
		return time.Time{}, time.Time{}, errors.New("since must be RFC3339 or YYYY-MM-DD")
	}
	var until time.Time
	if untilRaw != "" {
		until, err = parseTimestamp(untilRaw)
		if err != nil {
			return time.Time{}, time.Time{}, errors.New("until must be RFC3339 or YYYY-MM-DD")
		}
		if !until.After(since) {
			return time.Time{}, time.Time{}, errors.New("until must be after since")
		}
	}
	return since, until, nil
}

func parseTimestamp(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.ParseInLocation("2006-01-02", s, time.Local)
}
