package settings

// DefaultHTTPAPIListen is the default loopback address for the opt-in HTTP API.
const DefaultHTTPAPIListen = "127.0.0.1:18765"

// HTTPAPI configures Voxt's opt-in built-in HTTP API server (docs/http-api.md).
// All fields omit zero values so older settings files load unchanged.
type HTTPAPI struct {
	Enabled    bool   `json:"enabled,omitempty"`
	ListenAddr string `json:"listenAddr,omitempty"`
	Token      string `json:"token,omitempty"`
	CORSOrigin string `json:"corsOrigin,omitempty"`
}

// ListenOrDefault returns the configured listen address or DefaultHTTPAPIListen.
func (h HTTPAPI) ListenOrDefault() string {
	if h.ListenAddr != "" {
		return h.ListenAddr
	}
	return DefaultHTTPAPIListen
}
