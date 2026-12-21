//go:build linux

package macx

import (
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"
)

func activate(int, time.Duration, func(func())) (bool, time.Duration) { return false, 0 }
func frontmost() App                                                  { return App{} }
func mouseButtonDown() bool                                           { return false }
func windowNumber(uintptr) int                                        { return 0 }
func windowAt(int, int) int                                           { return 0 }
func windowServerFrame(uintptr) (WindowFrame, bool)                   { return WindowFrame{}, false }
func accessibilityFocusedWindowFrame(int) (WindowFrame, bool)         { return WindowFrame{}, false }
func windowServerFocusedWindowFrame(int) (WindowFrame, bool)          { return WindowFrame{}, false }

func systemProxies() Proxies {
	p := Proxies{
		HTTP:  proxyHostPort(firstEnv("HTTP_PROXY", "http_proxy")),
		HTTPS: proxyHostPort(firstEnv("HTTPS_PROXY", "https_proxy")),
	}
	if np := firstEnv("NO_PROXY", "no_proxy"); np != "" {
		for _, item := range strings.Split(np, ",") {
			if s := strings.TrimSpace(item); s != "" {
				p.Exceptions = append(p.Exceptions, s)
			}
		}
	}
	if p.HTTP != "" || p.HTTPS != "" {
		return p
	}
	return gnomeProxies()
}

func gnomeProxies() Proxies {
	if _, err := exec.LookPath("gsettings"); err != nil {
		return Proxies{}
	}
	mode := gsettingsGet("org.gnome.system.proxy", "mode")
	if mode != "manual" {
		return Proxies{}
	}
	var p Proxies
	if host := gsettingsGet("org.gnome.system.proxy.http", "host"); host != "" {
		if port := gsettingsGet("org.gnome.system.proxy.http", "port"); port != "" && port != "0" {
			p.HTTP = host + ":" + port
		}
	}
	if host := gsettingsGet("org.gnome.system.proxy.https", "host"); host != "" {
		if port := gsettingsGet("org.gnome.system.proxy.https", "port"); port != "" && port != "0" {
			p.HTTPS = host + ":" + port
		}
	}
	return p
}

func gsettingsGet(schema, key string) string {
	out, err := exec.Command("gsettings", "get", schema, key).Output()
	if err != nil {
		return ""
	}
	return strings.Trim(strings.TrimSpace(string(out)), "'\"")
}

func firstEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func proxyHostPort(raw string) string {
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Host
}
