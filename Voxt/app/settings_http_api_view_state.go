package main

import (
	"fmt"
	"strings"

	"github.com/sgl-project/sglang-omni/Voxt/internal/i18n"
	"github.com/sgl-project/sglang-omni/Voxt/internal/settings"
)

type httpAPIViewState struct {
	Enabled     bool   `json:"enabled,omitempty"`
	Running     bool   `json:"running,omitempty"`
	EnvOverride bool   `json:"env_override,omitempty"`
	Addr        string `json:"addr,omitempty"`
	DefaultAddr string `json:"default_addr,omitempty"`
	StatusText  string `json:"status_text,omitempty"`
	ErrorText   string `json:"error_text,omitempty"`
	CurlExample string `json:"curl_example,omitempty"`
}

type httpAPIStateInput struct {
	Pref        settings.HTTPAPI
	Running     bool
	Addr        string
	LastErr     string
	EnvOverride bool
}

func buildHTTPAPIViewState(translator *i18n.Translator, input httpAPIStateInput) httpAPIViewState {
	st := httpAPIViewState{
		Enabled:     input.Pref.Enabled,
		Running:     input.Running,
		EnvOverride: input.EnvOverride,
		Addr:        input.Addr,
		DefaultAddr: settings.DefaultHTTPAPIListen,
		ErrorText:   strings.TrimSpace(input.LastErr),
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
	if input.Running && input.Addr != "" {
		st.CurlExample = buildHTTPAPICurlExample(input.Addr, strings.TrimSpace(input.Pref.Token))
	}
	return st
}

func buildHTTPAPICurlExample(addr, token string) string {
	host := addr
	if strings.HasPrefix(host, "0.0.0.0:") {
		host = "127.0.0.1:" + strings.TrimPrefix(host, "0.0.0.0:")
	} else if strings.HasPrefix(host, "[::]:") {
		host = "127.0.0.1:" + strings.TrimPrefix(host, "[::]:")
	}
	if token != "" {
		return fmt.Sprintf(`curl -H "Authorization: Bearer %s" http://%s/v1/status`, token, host)
	}
	return fmt.Sprintf("curl http://%s/v1/status", host)
}
