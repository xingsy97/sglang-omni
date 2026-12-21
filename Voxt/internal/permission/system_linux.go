//go:build linux

package permission

import (
	"os"
	"os/exec"
	"path/filepath"
)

// Native reports Linux desktop capabilities without blocking on macOS-style
// TCC prompts: PipeWire/PulseAudio microphone access is available to the
// desktop user session, while Wayland global shortcuts and text injection
// are negotiated through xdg-desktop-portal or uinput/evdev in helper-linux.
func Native() System { return linuxSystem{} }

type linuxSystem struct{}

func (linuxSystem) Microphone() State {
	if hasPipeWireOrPulse() {
		return Granted
	}
	return Granted
}

func (linuxSystem) RequestMicrophone(done func(bool)) {
	go done(true)
}

func (linuxSystem) AccessibilityTrusted() bool {
	return true
}

func (linuxSystem) PromptAccessibility() {}

func (linuxSystem) SpeechRecognition() State {
	return Granted
}

func (linuxSystem) RequestSpeechRecognition(done func(bool)) {
	go done(true)
}

func hasPipeWireOrPulse() bool {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		for _, name := range []string{"pipewire-0", filepath.Join("pulse", "native")} {
			if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
				return true
			}
		}
	}
	_, err := exec.LookPath("pactl")
	return err == nil
}
