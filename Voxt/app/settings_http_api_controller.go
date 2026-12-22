package main

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"time"

	"github.com/sgl-project/sglang-omni/Voxt/internal/i18n"
	"github.com/sgl-project/sglang-omni/Voxt/internal/settings"
)

type httpAPIActions interface {
	setHTTPAPIEnabled(on bool)
	saveHTTPAPIConfig(listenAddr, token string)
	generateHTTPAPIToken()
	copyHTTPAPIToken()
	copyHTTPAPICurl()
	copyHTTPAPIAgentPrompt()
	clearHTTPAPIRequests()
}

func (a *app) httpAPIModel(now time.Time) httpAPIViewState {
	inFlight, requests := a.httpAPIAuditSnapshot()
	return buildHTTPAPIViewState(i18n.CurrentTranslator(), httpAPIStateInput{
		Pref:          a.prefs.Privacy.HTTPAPI,
		Running:       a.httpAPI.running,
		Addr:          a.httpAPI.addr,
		ActiveToken:   a.httpAPI.token,
		HistoryAccess: a.prefs.Privacy.HistoryAccess,
		LastErr:       a.httpAPI.lastErr,
		EnvOverride:   a.httpAPI.envOverride,
		InFlight:      inFlight,
		Requests:      requests,
		Now:           now,
	})
}

func (a *app) setHTTPAPIEnabled(on bool) {
	listen := strings.TrimSpace(a.settingsForm.httpAPIListen)
	if listen == "" {
		listen = a.prefs.Privacy.HTTPAPI.ListenOrDefault()
	}
	token := strings.TrimSpace(a.settingsForm.httpAPIToken)
	a.settingsForm.httpAPIEnabled = on
	a.settingsForm.httpAPIListen = listen
	a.settingsForm.httpAPIToken = token
	a.updateSettings(func(s *settings.Settings) {
		s.Privacy.HTTPAPI.Enabled = on
		s.Privacy.HTTPAPI.ListenAddr = listen
		s.Privacy.HTTPAPI.Token = token
	})
	if err := a.reconcileHTTPAPI(); err != nil {
		a.toast(i18n.T("HTTP API could not start: %v", err))
		return
	}
	if on && a.httpAPI.running {
		a.toast(i18n.T("HTTP API listening on http://%s", a.httpAPI.addr))
	} else if !on {
		a.toast(i18n.T("HTTP API stopped"))
	}
}

func (a *app) saveHTTPAPIConfig(listenAddr, token string) {
	listen := strings.TrimSpace(listenAddr)
	if listen == "" {
		listen = settings.DefaultHTTPAPIListen
	}
	tok := strings.TrimSpace(token)
	a.settingsForm.httpAPIListen = listen
	a.settingsForm.httpAPIToken = tok
	a.updateSettings(func(s *settings.Settings) {
		s.Privacy.HTTPAPI.ListenAddr = listen
		s.Privacy.HTTPAPI.Token = tok
	})
	if err := a.reconcileHTTPAPI(); err != nil {
		a.toast(i18n.T("HTTP API could not start: %v", err))
		return
	}
	if a.httpAPI.running {
		a.toast(i18n.T("HTTP API listening on http://%s", a.httpAPI.addr))
	} else {
		a.toast(i18n.T("HTTP API settings saved"))
	}
}

func (a *app) generateHTTPAPIToken() {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		a.toast(i18n.T("Could not generate a token"))
		return
	}
	tok := "voxt_" + hex.EncodeToString(buf[:])
	listen := strings.TrimSpace(a.settingsForm.httpAPIListen)
	if listen == "" {
		listen = a.prefs.Privacy.HTTPAPI.ListenOrDefault()
	}
	a.settingsForm.httpAPIListen = listen
	a.settingsForm.httpAPIToken = tok
	a.updateSettings(func(s *settings.Settings) {
		s.Privacy.HTTPAPI.ListenAddr = listen
		s.Privacy.HTTPAPI.Token = tok
	})
	if err := a.reconcileHTTPAPI(); err != nil {
		a.toast(i18n.T("HTTP API could not start: %v", err))
		return
	}
	a.toast(i18n.T("Generated a new HTTP API token"))
}

func (a *app) copyHTTPAPIToken() {
	tok := strings.TrimSpace(a.settingsForm.httpAPIToken)
	if tok == "" {
		tok = strings.TrimSpace(a.prefs.Privacy.HTTPAPI.Token)
	}
	if tok == "" {
		a.toast(i18n.T("No token to copy"))
		return
	}
	a.copyHistoryText(tok)
}

func (a *app) copyHTTPAPICurl() {
	st := a.httpAPIModel(time.Now())
	if st.CurlExample == "" {
		return
	}
	a.copyHistoryText(st.CurlExample)
}

func (a *app) copyHTTPAPIAgentPrompt() {
	st := a.httpAPIModel(time.Now())
	if st.AgentPrompt == "" {
		return
	}
	a.copyHistoryText(st.AgentPrompt)
}
