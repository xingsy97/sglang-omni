//go:build linux

package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
	"os/exec"
	"strings"
	"sync"
	"time"
)

type clipboardSnapshot struct {
	hasText bool
	text    []byte
	mime    string
}

type linuxClipboard struct {
	mu          sync.Mutex
	restoreDone chan struct{}
}

func newLinuxClipboard() *linuxClipboard {
	return &linuxClipboard{}
}

func (c *linuxClipboard) waitRestore(timeout time.Duration) {
	c.mu.Lock()
	ch := c.restoreDone
	c.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case <-ch:
	case <-time.After(timeout):
	}
}

func (c *linuxClipboard) setRestorePending() chan struct{} {
	ch := make(chan struct{})
	c.mu.Lock()
	c.restoreDone = ch
	c.mu.Unlock()
	return ch
}

func (c *linuxClipboard) clearRestorePending(ch chan struct{}) {
	close(ch)
	c.mu.Lock()
	if c.restoreDone == ch {
		c.restoreDone = nil
	}
	c.mu.Unlock()
}

func (c *linuxClipboard) readText(primary bool) (string, bool) {
	args := []string{"--no-newline", "--type", "text/plain;charset=utf-8"}
	if primary {
		args = append([]string{"--primary"}, args...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "wl-paste", args...).Output()
	if err != nil {
		// Retry without charset suffix for compositors offering plain text/plain.
		fallback := []string{"--no-newline", "--type", "text/plain"}
		if primary {
			fallback = append([]string{"--primary"}, fallback...)
		}
		out, err = exec.CommandContext(ctx, "wl-paste", fallback...).Output()
		if err != nil {
			return "", false
		}
	}
	return string(out), true
}

func (c *linuxClipboard) snapshot() clipboardSnapshot {
	txt, ok := c.readText(false)
	if !ok {
		return clipboardSnapshot{}
	}
	return clipboardSnapshot{hasText: true, text: []byte(txt), mime: "text/plain;charset=utf-8"}
}

func (c *linuxClipboard) writeText(text string) error {
	if !hasCommand("wl-copy") {
		return fmt.Errorf("wl-copy (wl-clipboard) is not installed")
	}
	cmd := exec.Command("wl-copy", "--type", "text/plain;charset=utf-8")
	cmd.Stdin = strings.NewReader(text)
	// wl-copy forks into background to serve Wayland selections; detach stdio.
	cmd.Stdout = nil
	cmd.Stderr = nil
	return cmd.Run()
}

func (c *linuxClipboard) restore(snap clipboardSnapshot, expectedText string) (restored, taken bool) {
	cur, ok := c.readText(false)
	if ok && cur != expectedText {
		return false, true
	}
	if !snap.hasText {
		_ = exec.Command("wl-copy", "--clear").Run()
		return true, false
	}
	if err := c.writeText(string(snap.text)); err != nil {
		return false, false
	}
	return true, false
}

func (c *linuxClipboard) readImageJPEG(maxSide int) ([]byte, bool, error) {
	if !hasCommand("wl-paste") {
		return nil, false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	typesOut, err := exec.CommandContext(ctx, "wl-paste", "--list-types").Output()
	if err != nil {
		return nil, false, nil
	}
	mime := pickImageMime(string(typesOut))
	if mime == "" {
		return nil, false, nil
	}
	raw, err := exec.CommandContext(ctx, "wl-paste", "--type", mime).Output()
	if err != nil || len(raw) == 0 {
		return nil, false, err
	}
	if len(raw) > 20<<20 {
		return nil, true, nil
	}
	if mime == "image/jpeg" {
		return raw, false, nil
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, false, err
	}
	_ = maxSide
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		return nil, false, err
	}
	return buf.Bytes(), false, nil
}

func pickImageMime(list string) string {
	hasText := false
	imgMime := ""
	for _, line := range strings.Split(list, "\n") {
		m := strings.TrimSpace(line)
		if strings.HasPrefix(m, "text/") {
			hasText = true
		}
		if m == "image/jpeg" || m == "image/png" {
			if imgMime == "" || m == "image/jpeg" {
				imgMime = m
			}
		}
	}
	// Follow proto contract: copied rich text that also ships an image is not an image.
	if hasText {
		return ""
	}
	return imgMime
}
