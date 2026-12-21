//go:build linux

package main

import (
	"os/exec"
	"strings"
	"time"

	"github.com/sgl-project/sglang-omni/Voxt/internal/helper/proto"
)

func (s *helperServer) handleTextFocus(msg proto.Message) {
	front := detectFrontmostApp()
	res := proto.FocusResult{
		PID:      front.PID,
		Editable: true,
	}
	if front.PID > 0 || front.BundleID != "" {
		app := front
		res.App = &app
	}
	s.result(msg.ID, res)
}

func (s *helperServer) handleTextSelection(msg proto.Message) {
	p, err := decodeParams[proto.SelectionParams](msg)
	if err != nil {
		s.fail(msg.ID, proto.CodeBadRequest, "invalid textio.selection: %v", err)
		return
	}
	start := time.Now()
	steps := []string{}

	// 1. Native Wayland Primary Selection covers mouse/keyboard highlights across
	// GNOME, GTK, Qt, Firefox, and Chromium without touching the clipboard.
	if txt, ok := s.clipboard.readText(true); ok && strings.TrimSpace(txt) != "" {
		steps = append(steps, "wayland-primary")
		s.result(msg.ID, proto.SelectionResult{
			Text:  txt,
			Via:   proto.ViaAX,
			MS:    msSince(start),
			Steps: steps,
		})
		return
	}
	steps = append(steps, "wayland-primary:empty")

	// 2. Fallback to synthetic Ctrl+C (when AllowCopy is set) with clipboard restore.
	if p.AllowCopy {
		snap := s.clipboard.snapshot()
		timeout := 300 * time.Millisecond
		if p.CopyTimeoutMS > 0 {
			timeout = time.Duration(p.CopyTimeoutMS) * time.Millisecond
		}
		if err := sendCopyShortcut(); err == nil {
			steps = append(steps, "copy-posted")
			deadline := time.Now().Add(timeout)
			for time.Now().Before(deadline) {
				if cur, ok := s.clipboard.readText(false); ok && cur != string(snap.text) && cur != "" {
					_, _ = s.clipboard.restore(snap, cur)
					s.result(msg.ID, proto.SelectionResult{
						Text:  cur,
						Via:   proto.ViaCopy,
						MS:    msSince(start),
						Steps: steps,
					})
					return
				}
				time.Sleep(25 * time.Millisecond)
			}
		}
	}

	s.result(msg.ID, proto.SelectionResult{
		Via:   proto.ViaNone,
		MS:    msSince(start),
		Steps: steps,
	})
}

func (s *helperServer) handleTextPaste(msg proto.Message) {
	p, err := decodeParams[proto.PasteParams](msg)
	if err != nil {
		s.fail(msg.ID, proto.CodeBadRequest, "invalid textio.paste: %v", err)
		return
	}
	start := time.Now()
	front := detectFrontmostApp()
	if p.TargetPID > 0 && front.PID > 0 && front.PID != p.TargetPID {
		f := front
		s.result(msg.ID, proto.PasteResult{
			Posted: false,
			MS:     msSince(start),
			Front:  &f,
		})
		return
	}

	snap := s.clipboard.snapshot()
	if err := s.clipboard.writeText(p.Text); err != nil {
		s.fail(msg.ID, proto.CodeInternal, "write wayland clipboard: %v", err)
		return
	}

	posted := sendPasteShortcut(isTerminalApp(front)) == nil
	if posted && len(p.Press) > 0 {
		delay := 120 * time.Millisecond
		if p.PressDelayMS > 0 {
			delay = time.Duration(p.PressDelayMS) * time.Millisecond
		}
		time.Sleep(delay)
		for _, kp := range p.Press {
			if code, ok := macKeyToLinuxCode(kp.Key); ok {
				_ = postUinputChord(protoModifiersToLinux(kp.Modifiers), code)
			}
		}
	}

	res := proto.PasteResult{
		Posted: posted,
		MS:     msSince(start),
	}
	if p.VerifyMS > 0 {
		res.Check = proto.CheckUnknown
	}
	if !p.KeepClipboard && posted {
		delay := 500 * time.Millisecond
		if p.RestoreDelayMS > 0 {
			delay = time.Duration(p.RestoreDelayMS) * time.Millisecond
		}
		doneCh := s.clipboard.setRestorePending()
		res.RestorePending = true
		go func() {
			defer s.clipboard.clearRestorePending(doneCh)
			time.Sleep(delay)
			_, _ = s.clipboard.restore(snap, p.Text)
		}()
	} else if !posted {
		res.Kept = true
	}

	s.result(msg.ID, res)
}

func (s *helperServer) handleTextWaitForRestore(msg proto.Message) {
	s.clipboard.waitRestore(2 * time.Second)
	s.result(msg.ID, proto.Empty{})
}

func (s *helperServer) handleTextRead(msg proto.Message) {
	if _, err := decodeParams[proto.ReadParams](msg); err != nil {
		s.fail(msg.ID, proto.CodeBadRequest, "invalid textio.read: %v", err)
		return
	}
	s.result(msg.ID, proto.ReadResult{Error: proto.ReadUnreadable})
}

func (s *helperServer) handleClipboardImage(msg proto.Message) {
	p, err := decodeParams[proto.ClipboardImageParams](msg)
	if err != nil {
		s.fail(msg.ID, proto.CodeBadRequest, "invalid clipboard.image: %v", err)
		return
	}
	maxSide := p.MaxSide
	if maxSide <= 0 || maxSide > proto.ScreenMaxSide {
		maxSide = proto.ScreenMaxSide
	}
	jpg, tooLarge, err := s.clipboard.readImageJPEG(maxSide)
	if err != nil {
		s.fail(msg.ID, proto.CodeInternal, "read clipboard image: %v", err)
		return
	}
	s.result(msg.ID, proto.ClipboardImageResult{JPEG: jpg, TooLarge: tooLarge})
}

func sendPasteShortcut(terminal bool) error {
	mods := []uint16{linKeyLeftCtrl}
	if terminal {
		mods = append(mods, linKeyLeftShift)
	}
	if err := postUinputChord(mods, linKeyV); err == nil {
		return nil
	}
	// Fallback for compositors / Ubuntu setups with wtype or ydotool installed.
	if hasCommand("wtype") {
		if terminal {
			return exec.Command("wtype", "-M", "ctrl", "-M", "shift", "-P", "v", "-p", "v", "-m", "shift", "-m", "ctrl").Run()
		}
		return exec.Command("wtype", "-M", "ctrl", "-P", "v", "-p", "v", "-m", "ctrl").Run()
	}
	if hasCommand("ydotool") {
		if terminal {
			return exec.Command("ydotool", "key", "29:1", "42:1", "47:1", "47:0", "42:0", "29:0").Run()
		}
		return exec.Command("ydotool", "key", "29:1", "47:1", "47:0", "29:0").Run()
	}
	return exec.ErrNotFound
}

func sendCopyShortcut() error {
	if err := postUinputChord([]uint16{linKeyLeftCtrl}, linKeyC); err == nil {
		return nil
	}
	if hasCommand("wtype") {
		return exec.Command("wtype", "-M", "ctrl", "-P", "c", "-p", "c", "-m", "ctrl").Run()
	}
	if hasCommand("ydotool") {
		return exec.Command("ydotool", "key", "29:1", "46:1", "46:0", "29:0").Run()
	}
	return exec.ErrNotFound
}

func isTerminalApp(app proto.App) bool {
	id := strings.ToLower(app.BundleID + " " + app.Name)
	for _, needle := range []string{
		"gnome-terminal", "ptyxis", "kgx", "console", "kitty",
		"alacritty", "wezterm", "foot", "tilix", "terminator", "konsole",
	} {
		if strings.Contains(id, needle) {
			return true
		}
	}
	return false
}

func msSince(t time.Time) float64 {
	return float64(time.Since(t).Microseconds()) / 1000.0
}
