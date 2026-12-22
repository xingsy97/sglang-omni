package main

// Privacy-preserving request awareness for the opt-in HTTP API: records only
// metadata (time, remote IP, client label, method/path, HTTP status, duration),
// never audio or text. Mirrors history_access_controller.go's audit log and
// first-seen system notification pattern.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/sgl-project/sglang-omni/Voxt/internal/core"
	"github.com/sgl-project/sglang-omni/Voxt/internal/httpapi"
	"github.com/sgl-project/sglang-omni/Voxt/internal/i18n"
	"github.com/sgl-project/sglang-omni/Voxt/internal/store"
)

const (
	httpAPIRequestsDoc      = "http_api_requests"
	httpAPIRequestsKept     = 100
	httpAPISeenKept         = 100
	httpAPIAuthWarnCooldown = time.Minute
)

type httpAPIRequestsDocument struct {
	Requests []httpapi.RequestEvent `json:"requests"`
	Seen     []string               `json:"seen"`
}

func loadHTTPAPIRequestsDoc(documents store.Documents) httpAPIRequestsDocument {
	if documents == nil {
		return httpAPIRequestsDocument{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	data, ok, err := documents.Get(ctx, httpAPIRequestsDoc)
	if err != nil || !ok {
		return httpAPIRequestsDocument{}
	}
	var doc httpAPIRequestsDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return httpAPIRequestsDocument{}
	}
	return doc
}

func (d *httpAPIRequestsDocument) addRequest(ev httpapi.RequestEvent) (isNewClient bool) {
	d.Requests = append([]httpapi.RequestEvent{ev}, d.Requests...)
	if len(d.Requests) > httpAPIRequestsKept {
		d.Requests = d.Requests[:httpAPIRequestsKept]
	}
	if ev.AuthFailed {
		return false
	}
	key := httpAPIClientKey(ev)
	if key == "" {
		return false
	}
	idx := slices.Index(d.Seen, key)
	isNewClient = idx < 0
	if idx >= 0 {
		d.Seen = slices.Delete(d.Seen, idx, idx+1)
	}
	d.Seen = append(d.Seen, key)
	if len(d.Seen) > httpAPISeenKept {
		d.Seen = d.Seen[len(d.Seen)-httpAPISeenKept:]
	}
	return isNewClient
}

func httpAPIClientKey(ev httpapi.RequestEvent) string {
	ip := strings.TrimSpace(ev.RemoteIP)
	client := strings.TrimSpace(ev.Client)
	if client != "" && ip != "" {
		return client + "@" + ip
	}
	if ip != "" {
		return ip
	}
	return client
}

func httpAPIClientLabel(ev httpapi.RequestEvent) string {
	ip := strings.TrimSpace(ev.RemoteIP)
	client := strings.TrimSpace(ev.Client)
	switch {
	case client != "" && ip != "":
		return fmt.Sprintf("%s (%s)", client, ip)
	case ip != "":
		return ip
	case client != "":
		return client
	default:
		return i18n.T("Unknown client")
	}
}

func (a *app) loadHTTPAPIRequests() {
	if a.lib == nil || a.lib.store == nil {
		return
	}
	doc := loadHTTPAPIRequestsDoc(a.lib.store.Documents())
	a.httpAPI.auditMu.Lock()
	a.httpAPI.requests = doc.Requests
	a.httpAPI.auditMu.Unlock()
}

func (a *app) httpAPIAuditSnapshot() (inFlight int, requests []httpapi.RequestEvent) {
	a.httpAPI.auditMu.Lock()
	defer a.httpAPI.auditMu.Unlock()
	return a.httpAPI.inFlight, slices.Clone(a.httpAPI.requests)
}

func (a *app) onHTTPAPIRequestStart(_, _, _ string) {
	a.httpAPI.auditMu.Lock()
	a.httpAPI.inFlight++
	a.httpAPI.auditMu.Unlock()
	a.post(func() {
		a.buildTrayMenu()
	})
}

func (a *app) onHTTPAPIRequestDone(ev httpapi.RequestEvent) {
	// Always log metadata only to Voxt's diagnostics log (never audio/text).
	sev := core.SeverityInfo
	if ev.AuthFailed || ev.Status >= 500 {
		sev = core.SeverityWarning
	}
	msg := fmt.Sprintf("%s %s -> %d (%dms) from %s", ev.Method, ev.Path, ev.Status, ev.DurationMS, ev.RemoteIP)
	if ev.Client != "" {
		msg += " [" + ev.Client + "]"
	}
	a.logs.Append(core.LogEntry{Time: ev.At, Level: sev, Source: httpAPISource, Message: msg})

	var isNewClient bool
	a.httpAPI.auditMu.Lock()
	if a.httpAPI.inFlight > 0 {
		a.httpAPI.inFlight--
	}
	var docs store.Documents
	if a.lib != nil && a.lib.store != nil {
		docs = a.lib.store.Documents()
	}
	doc := loadHTTPAPIRequestsDoc(docs)
	isNewClient = doc.addRequest(ev)
	if docs != nil {
		if data, err := json.Marshal(doc); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err = docs.Put(ctx, httpAPIRequestsDoc, data)
			cancel()
			if err != nil {
				log.Printf("http api: could not save request log: %v", err)
			}
		}
	}
	a.httpAPI.requests = slices.Clone(doc.Requests)
	a.httpAPI.auditMu.Unlock()

	a.post(func() {
		a.buildTrayMenu()
		if ev.AuthFailed {
			a.maybeWarnHTTPAPIAuth(ev)
			return
		}
		if isNewClient {
			a.notify(core.SeverityInfo,
				i18n.T("%s called the HTTP API", httpAPIClientLabel(ev)),
				i18n.T("Recent HTTP API requests are listed in Settings → Privacy."),
				"voxtnew://settings/privacy")
		}
	})
}

func (a *app) maybeWarnHTTPAPIAuth(ev httpapi.RequestEvent) {
	ip := strings.TrimSpace(ev.RemoteIP)
	if ip == "" {
		ip = "unknown"
	}
	a.httpAPI.auditMu.Lock()
	if a.httpAPI.lastAuthWarn == nil {
		a.httpAPI.lastAuthWarn = map[string]time.Time{}
	}
	now := ev.At
	if now.IsZero() {
		now = time.Now()
	}
	if prev, ok := a.httpAPI.lastAuthWarn[ip]; ok && now.Sub(prev) < httpAPIAuthWarnCooldown {
		a.httpAPI.auditMu.Unlock()
		return
	}
	a.httpAPI.lastAuthWarn[ip] = now
	a.httpAPI.auditMu.Unlock()
	a.notify(core.SeverityWarning,
		i18n.T("Blocked an unauthorised HTTP API request from %s", ip),
		i18n.T("Check Settings → Privacy → HTTP API if you did not expect this."),
		"voxtnew://settings/privacy")
}

func (a *app) clearHTTPAPIRequests() {
	a.httpAPI.auditMu.Lock()
	if a.lib != nil && a.lib.store != nil {
		data, err := json.Marshal(httpAPIRequestsDocument{})
		if err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err = a.lib.store.Documents().Put(ctx, httpAPIRequestsDoc, data)
			cancel()
		}
		if err != nil {
			log.Printf("http api: could not clear request log: %v", err)
		}
	}
	a.httpAPI.requests = nil
	a.httpAPI.lastAuthWarn = nil
	a.httpAPI.auditMu.Unlock()
	a.buildTrayMenu()
	a.toast(i18n.T("Cleared HTTP API request log"))
}
