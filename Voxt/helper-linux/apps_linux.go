//go:build linux

package main

import (
	"bufio"
	"bytes"
	"image"
	"image/jpeg"
	_ "image/png"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sgl-project/sglang-omni/Voxt/internal/helper/proto"
)

func (s *helperServer) handleAppFrontmost(msg proto.Message) {
	s.result(msg.ID, detectFrontmostApp())
}

func (s *helperServer) handleAppList(msg proto.Message) {
	p, err := decodeParams[proto.AppListParams](msg)
	if err != nil {
		s.fail(msg.ID, proto.CodeBadRequest, "invalid app.list: %v", err)
		return
	}
	apps := listDesktopApps(p.Installed)
	s.result(msg.ID, proto.AppListResult{Apps: apps})
}

func (s *helperServer) handleAppIcons(msg proto.Message) {
	p, err := decodeParams[proto.AppIconsParams](msg)
	if err != nil {
		s.fail(msg.ID, proto.CodeBadRequest, "invalid app.icons: %v", err)
		return
	}
	icons := make([]proto.AppIcon, 0, min(len(p.Apps), proto.MaxIcons))
	for i, ref := range p.Apps {
		if i >= proto.MaxIcons {
			break
		}
		pngData := loadDesktopIconPNG(ref)
		icons = append(icons, proto.AppIcon{
			BundleID: ref.BundleID,
			PNG:      pngData,
		})
	}
	s.result(msg.ID, proto.AppIconsResult{Icons: icons})
}

func (s *helperServer) handleBrowserURL(msg proto.Message) {
	p, err := decodeParams[proto.BrowserURLParams](msg)
	if err != nil {
		s.fail(msg.ID, proto.CodeBadRequest, "invalid browser.url: %v", err)
		return
	}
	start := time.Now()
	bid := p.BundleID
	if bid == "" {
		bid = detectFrontmostApp().BundleID
	}
	// On Wayland, reading a browser tab's URL without an extension requires
	// AT-SPI2 accessibility to be enabled; degrade cleanly with URLViaNone.
	s.result(msg.ID, proto.BrowserURLResult{
		BundleID: bid,
		Via:      proto.URLViaNone,
		MS:       msSince(start),
	})
}

func (s *helperServer) handleScreenWindow(msg proto.Message) {
	if _, err := decodeParams[proto.ScreenWindowParams](msg); err != nil {
		s.fail(msg.ID, proto.CodeBadRequest, "invalid screen.window: %v", err)
		return
	}
	jpg, err := captureScreenJPEG()
	if err != nil {
		s.result(msg.ID, proto.ScreenWindowResult{})
		return
	}
	s.result(msg.ID, proto.ScreenWindowResult{JPEG: jpg})
}

// detectFrontmostApp resolves the active desktop application on Ubuntu GNOME
// Wayland. When GNOME Shell exposes active window info via AT-SPI2 or
// focused window extension, it returns PID and app ID; otherwise returns an
// empty App so callers fall back safely.
func detectFrontmostApp() proto.App {
	// If running under GNOME with gdbus available, query focused window extension if present.
	if hasCommand("gdbus") && os.Getenv("DBUS_SESSION_BUS_ADDRESS") != "" {
		out, err := exec.Command(
			"gdbus", "call", "--session",
			"--dest", "org.gnome.Shell",
			"--object-path", "/org/gnome/shell/extensions/FocusedWindow",
			"--method", "org.gnome.shell.extensions.FocusedWindow.Get",
		).Output()
		if err == nil {
			if app := parseFocusedWindowJSON(string(out)); app.BundleID != "" || app.PID > 0 {
				return app
			}
		}
	}
	return proto.App{}
}

func parseFocusedWindowJSON(raw string) proto.App {
	// Minimal parser for FocusedWindow extension output containing wm_class/pid.
	var app proto.App
	if idx := strings.Index(raw, `"wm_class"`); idx >= 0 {
		sub := raw[idx:]
		if q1 := strings.Index(sub, `: "`); q1 >= 0 {
			rest := sub[q1+3:]
			if q2 := strings.IndexByte(rest, '"'); q2 > 0 {
				app.BundleID = rest[:q2]
				app.Name = rest[:q2]
			}
		}
	}
	return app
}

func listDesktopApps(includeInstalled bool) []proto.AppInfo {
	if !includeInstalled {
		return []proto.AppInfo{}
	}
	dirs := desktopSearchDirs()
	seen := map[string]bool{}
	var apps []proto.AppInfo
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".desktop") {
				continue
			}
			id := strings.TrimSuffix(e.Name(), ".desktop")
			if seen[id] {
				continue
			}
			fp := filepath.Join(dir, e.Name())
			name, noDisplay := parseDesktopEntry(fp)
			if noDisplay || name == "" {
				continue
			}
			seen[id] = true
			apps = append(apps, proto.AppInfo{
				BundleID: id,
				Name:     name,
				Path:     fp,
			})
		}
	}
	sort.Slice(apps, func(i, j int) bool { return apps[i].Name < apps[j].Name })
	return apps
}

func desktopSearchDirs() []string {
	var dirs []string
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".local", "share", "applications"))
	}
	dirs = append(dirs,
		"/usr/local/share/applications",
		"/usr/share/applications",
		"/var/lib/snapd/desktop/applications",
		"/var/lib/flatpak/exports/share/applications",
	)
	return dirs
}

func parseDesktopEntry(path string) (name string, noDisplay bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", true
	}
	defer f.Close()
	inMain := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			inMain = line == "[Desktop Entry]"
			continue
		}
		if !inMain {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			switch k {
			case "Name":
				if name == "" {
					name = v
				}
			case "NoDisplay", "Hidden":
				if strings.EqualFold(v, "true") {
					noDisplay = true
				}
			}
		}
	}
	return name, noDisplay
}

func loadDesktopIconPNG(ref proto.AppRef) []byte {
	if ref.Path == "" {
		return nil
	}
	f, err := os.Open(ref.Path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var iconName string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "Icon="); ok {
			iconName = v
			break
		}
	}
	if iconName == "" {
		return nil
	}
	if filepath.IsAbs(iconName) && strings.HasSuffix(strings.ToLower(iconName), ".png") {
		b, _ := os.ReadFile(iconName)
		return b
	}
	for _, base := range []string{
		"/usr/share/icons/hicolor/64x64/apps",
		"/usr/share/icons/hicolor/128x128/apps",
		"/usr/share/icons/hicolor/48x48/apps",
		"/usr/local/share/icons/hicolor/64x64/apps",
		"/usr/local/share/icons/hicolor/48x48/apps",
		"/usr/share/pixmaps",
	} {
		if b, err := os.ReadFile(filepath.Join(base, iconName+".png")); err == nil {
			return b
		}
	}
	return nil
}

func captureScreenJPEG() ([]byte, error) {
	tmp, err := os.CreateTemp("", "voxt-screen-*.png")
	if err != nil {
		return nil, err
	}
	path := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(path)

	switch {
	case hasCommand("gnome-screenshot"):
		if err := exec.Command("gnome-screenshot", "-w", "-f", path).Run(); err != nil {
			return nil, err
		}
	case hasCommand("grim"):
		if err := exec.Command("grim", path).Run(); err != nil {
			return nil, err
		}
	default:
		return nil, exec.ErrNotFound
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: 80}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
