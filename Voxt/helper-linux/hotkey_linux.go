//go:build linux

package main

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sgl-project/sglang-omni/Voxt/internal/helper/proto"
)

type linuxHotkeys struct {
	server *helperServer
	rec    *hotkeyRecognizer

	mu        sync.Mutex
	installed bool
	backend   string // "portal" | "evdev" | ""
	lastErr   string
	stopCh    chan struct{}
	recordCh  chan string
	recordMu  sync.Mutex
}

func newLinuxHotkeys(s *helperServer) *linuxHotkeys {
	return &linuxHotkeys{
		server: s,
		rec:    newHotkeyRecognizer(),
	}
}

func (h *linuxHotkeys) close() {
	h.stopBackend()
}

func (h *linuxHotkeys) stopBackend() {
	h.mu.Lock()
	ch := h.stopCh
	h.stopCh = nil
	h.installed = false
	h.backend = ""
	h.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (h *linuxHotkeys) status() proto.HotkeyStatus {
	bindings, events := h.rec.stats()
	h.mu.Lock()
	defer h.mu.Unlock()
	return proto.HotkeyStatus{
		Installed:     h.installed,
		Accessibility: h.installed || probeLinuxEnv().Wayland,
		Bindings:      bindings,
		Events:        events,
		Error:         h.lastErr,
	}
}

func (s *helperServer) handleHotkeyStatus(msg proto.Message) {
	s.result(msg.ID, s.hotkeys.status())
}

func (s *helperServer) handleHotkeyConfigure(msg proto.Message) {
	p, err := decodeParams[proto.HotkeyConfigureParams](msg)
	if err != nil {
		s.fail(msg.ID, proto.CodeBadRequest, "invalid hotkey.configure: %v", err)
		return
	}
	s.hotkeys.rec.configure(p)
	if len(p.Bindings) == 0 {
		s.hotkeys.stopBackend()
		s.result(msg.ID, s.hotkeys.status())
		return
	}
	s.hotkeys.ensureBackend(p.Bindings)
	s.result(msg.ID, s.hotkeys.status())
}

func (s *helperServer) handleHotkeyRecord(msg proto.Message) {
	p, err := decodeParams[proto.HotkeyRecordParams](msg)
	if err != nil {
		s.fail(msg.ID, proto.CodeBadRequest, "invalid hotkey.record: %v", err)
		return
	}
	timeout := 15 * time.Second
	if p.TimeoutSeconds > 0 {
		timeout = time.Duration(p.TimeoutSeconds * float64(time.Second))
	}
	ch := make(chan string, 1)
	s.hotkeys.recordMu.Lock()
	s.hotkeys.recordCh = ch
	s.hotkeys.recordMu.Unlock()

	go func() {
		defer func() {
			s.hotkeys.recordMu.Lock()
			if s.hotkeys.recordCh == ch {
				s.hotkeys.recordCh = nil
			}
			s.hotkeys.recordMu.Unlock()
		}()
		select {
		case keys, ok := <-ch:
			if !ok {
				s.fail(msg.ID, proto.CodeCancelled, "hotkey record cancelled")
				return
			}
			s.result(msg.ID, proto.HotkeyRecordResult{Keys: keys})
		case <-time.After(timeout):
			s.fail(msg.ID, proto.CodeTimeout, "timed out waiting for shortcut")
		}
	}()
}

func (s *helperServer) handleHotkeyCancelRecord(msg proto.Message) {
	s.hotkeys.recordMu.Lock()
	ch := s.hotkeys.recordCh
	s.hotkeys.recordCh = nil
	s.hotkeys.recordMu.Unlock()
	if ch != nil {
		close(ch)
	}
	s.result(msg.ID, proto.Empty{})
}

func (h *linuxHotkeys) ensureBackend(bindings []proto.HotkeyBinding) {
	h.mu.Lock()
	if h.installed {
		h.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	h.stopCh = stop
	h.mu.Unlock()

	prefer := strings.ToLower(os.Getenv("VOXT_LINUX_HOTKEY_BACKEND"))
	// Evdev gives full single-modifier Push-to-Talk parity on Ubuntu Wayland
	// when the user is in the input group. Otherwise fall back to the
	// standard xdg-desktop-portal GlobalShortcuts D-Bus monitor.
	if prefer != "portal" && hasReadableEvdev() {
		if err := h.startEvdev(stop); err == nil {
			h.setInstalled("evdev", "")
			return
		}
	}
	if probePortalInterface("org.freedesktop.portal.GlobalShortcuts") {
		if err := h.startPortalMonitor(stop, bindings); err == nil {
			h.setInstalled("portal", "")
			return
		}
	}
	h.setInstalled("", "grant xdg-desktop-portal GlobalShortcuts or add user to input group for evdev")
}

func (h *linuxHotkeys) setInstalled(backend, errMsg string) {
	h.mu.Lock()
	h.backend = backend
	h.installed = backend != ""
	h.lastErr = errMsg
	h.mu.Unlock()
}

// startPortalMonitor listens for xdg-desktop-portal GlobalShortcuts
// Activated / Deactivated D-Bus signals on Ubuntu LTS GNOME Wayland.
func (h *linuxHotkeys) startPortalMonitor(stop <-chan struct{}, bindings []proto.HotkeyBinding) error {
	if !hasCommand("gdbus") {
		return fmt.Errorf("gdbus not installed")
	}
	cmd := exec.Command(
		"gdbus", "monitor", "--session",
		"--dest", "org.freedesktop.portal.Desktop",
		"--object-path", "/org/freedesktop/portal/desktop",
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	behaviorByID := map[string]string{}
	for _, b := range bindings {
		behaviorByID[b.ID] = b.Behavior
	}
	go func() {
		<-stop
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}()
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			line := sc.Text()
			if !strings.Contains(line, "org.freedesktop.portal.GlobalShortcuts.") {
				continue
			}
			id, phase := parsePortalShortcutSignal(line)
			if id == "" || phase == "" {
				continue
			}
			behavior := behaviorByID[id]
			if behavior == "" {
				behavior = proto.BehaviorLongPress
			}
			if behavior == proto.BehaviorTap && phase == proto.PhaseUp {
				continue
			}
			if behavior == proto.BehaviorTap {
				phase = proto.PhaseTrigger
			}
			front := detectFrontmostApp()
			h.server.notify(proto.MethodHotkeyEvent, proto.HotkeyEventParams{
				Binding:  id,
				Phase:    phase,
				Behavior: behavior,
				T:        h.server.monotonicMS(),
				Front:    &front,
			})
		}
	}()
	return nil
}

func parsePortalShortcutSignal(line string) (id, phase string) {
	switch {
	case strings.Contains(line, ".Activated "):
		phase = proto.PhaseDown
	case strings.Contains(line, ".Deactivated "):
		phase = proto.PhaseUp
	default:
		return "", ""
	}
	// Example gdbus line: ...Activated (objectpath '/...', 'transcribe/0', uint64 ..., {})
	parts := strings.Split(line, "'")
	if len(parts) >= 4 {
		return parts[3], phase
	}
	return "", ""
}

// Linux input_event (64-bit little-endian): sec(8), usec(8), type(2), code(2), value(4).
const (
	evKey           = 1
	inputEventBytes = 24
)

func (h *linuxHotkeys) startEvdev(stop <-chan struct{}) error {
	paths, err := filepath.Glob("/dev/input/event*")
	if err != nil || len(paths) == 0 {
		return fmt.Errorf("no /dev/input/event* devices")
	}
	opened := 0
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		opened++
		go h.readEvdevLoop(f, stop)
	}
	if opened == 0 {
		return fmt.Errorf("no readable evdev keyboard device")
	}
	return nil
}

func (h *linuxHotkeys) readEvdevLoop(f *os.File, stop <-chan struct{}) {
	go func() {
		<-stop
		_ = f.Close()
	}()
	buf := make([]byte, inputEventBytes)
	for {
		if _, err := f.Read(buf); err != nil {
			return
		}
		evType := binary.LittleEndian.Uint16(buf[16:18])
		code := binary.LittleEndian.Uint16(buf[18:20])
		val := int32(binary.LittleEndian.Uint32(buf[20:24]))
		if evType != evKey || (val != 0 && val != 1) {
			continue
		}
		kev, ok := linuxCodeToKeyEvent(code, val == 1, time.Now())
		if !ok {
			continue
		}
		if kev.pressed {
			h.maybeDeliverRecord(code)
		}
		events := h.rec.process(kev, h.server.monotonicMS())
		for i := range events {
			front := detectFrontmostApp()
			events[i].Front = &front
			h.server.notify(proto.MethodHotkeyEvent, events[i])
		}
	}
}

func (h *linuxHotkeys) maybeDeliverRecord(code uint16) {
	h.recordMu.Lock()
	ch := h.recordCh
	h.recordMu.Unlock()
	if ch == nil {
		return
	}
	name := linuxKeyDisplayName(code)
	if name == "" {
		return
	}
	select {
	case ch <- name:
	default:
	}
}
