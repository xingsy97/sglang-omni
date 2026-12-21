//go:build linux

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/sgl-project/sglang-omni/Voxt/internal/helper/proto"
)

type linuxEnvCaps struct {
	Wayland           bool
	GNOME             bool
	PipeWire          bool
	PortalShortcuts   bool
	PortalRemoteInput bool
	PortalScreenshot  bool
	EvdevReadable     bool
	UinputWritable    bool
	WlClipboard       bool
}

func probeLinuxEnv() linuxEnvCaps {
	desktop := strings.ToLower(os.Getenv("XDG_CURRENT_DESKTOP"))
	caps := linuxEnvCaps{
		Wayland:        os.Getenv("WAYLAND_DISPLAY") != "" || strings.EqualFold(os.Getenv("XDG_SESSION_TYPE"), "wayland"),
		GNOME:          strings.Contains(desktop, "gnome") || strings.Contains(desktop, "ubuntu"),
		PipeWire:       hasPipeWireRuntime(),
		EvdevReadable:  hasReadableEvdev(),
		UinputWritable: hasWritableUinput(),
		WlClipboard:    hasCommand("wl-copy") && hasCommand("wl-paste"),
	}
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") != "" && hasCommand("gdbus") {
		caps.PortalShortcuts = probePortalInterface("org.freedesktop.portal.GlobalShortcuts")
		caps.PortalRemoteInput = probePortalInterface("org.freedesktop.portal.RemoteDesktop")
		caps.PortalScreenshot = probePortalInterface("org.freedesktop.portal.Screenshot")
	}
	return caps
}

func hasPipeWireRuntime() bool {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		for _, name := range []string{"pipewire-0", filepath.Join("pulse", "native")} {
			if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
				return true
			}
		}
	}
	return hasCommand("pactl") || hasCommand("pw-record")
}

func hasReadableEvdev() bool {
	matches, err := filepath.Glob("/dev/input/event*")
	if err != nil {
		return false
	}
	for _, p := range matches {
		f, err := os.Open(p)
		if err == nil {
			_ = f.Close()
			return true
		}
	}
	return false
}

func hasWritableUinput() bool {
	f, err := os.OpenFile("/dev/uinput", os.O_WRONLY, 0)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

func hasCommand(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

func probePortalInterface(iface string) bool {
	out, err := exec.Command(
		"gdbus", "introspect", "--session",
		"--dest", "org.freedesktop.portal.Desktop",
		"--object-path", "/org/freedesktop/portal/desktop",
	).Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), iface)
}

func buildPermissionsResult(caps linuxEnvCaps) proto.PermissionsResult {
	mic := proto.PermDenied
	if caps.PipeWire {
		mic = proto.PermGranted
	}
	sysAudio := proto.PermDenied
	if caps.PipeWire {
		sysAudio = proto.PermGranted
	}
	// On Ubuntu LTS GNOME Wayland, hotkey + paste works through either
	// xdg-desktop-portal (GlobalShortcuts/RemoteDesktop) or evdev/uinput.
	accessibility := caps.PortalShortcuts || caps.PortalRemoteInput || caps.EvdevReadable || caps.UinputWritable || caps.Wayland
	return proto.PermissionsResult{
		Microphone:        mic,
		Accessibility:     accessibility,
		SpeechRecognition: proto.PermGranted,
		ScreenRecording:   caps.PortalScreenshot || hasCommand("gnome-screenshot"),
		SystemAudio:       sysAudio,
	}
}

func (s *helperServer) handlePermissionsStatus(msg proto.Message) {
	s.result(msg.ID, buildPermissionsResult(probeLinuxEnv()))
}

func (s *helperServer) handlePermissionsRequest(msg proto.Message) {
	if _, err := decodeParams[proto.PermissionsRequestParams](msg); err != nil {
		s.fail(msg.ID, proto.CodeBadRequest, "invalid permissions.request: %v", err)
		return
	}
	s.result(msg.ID, buildPermissionsResult(probeLinuxEnv()))
}
