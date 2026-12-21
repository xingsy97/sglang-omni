//go:build linux

package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sgl-project/sglang-omni/Voxt/internal/helper/proto"
)

func runRequests(t *testing.T, reqs ...proto.Message) []proto.Message {
	t.Helper()
	var in bytes.Buffer
	for _, r := range reqs {
		b, err := proto.Encode(r)
		if err != nil {
			t.Fatalf("encode request %s: %v", r.Method, err)
		}
		in.Write(b)
		in.WriteByte('\n')
	}
	var out bytes.Buffer
	srv := newHelperServer(&out)
	defer srv.close()
	if err := srv.run(&in); err != nil {
		t.Fatalf("server.run: %v", err)
	}
	var msgs []proto.Message
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		m, err := proto.Decode([]byte(line))
		if err != nil {
			t.Fatalf("decode response %q: %v", line, err)
		}
		msgs = append(msgs, m)
	}
	return msgs
}

func TestServerHandshakeAndGuards(t *testing.T) {
	reqBeforeHello, _ := proto.NewRequest("r0", proto.MethodPermissionsStatus, proto.Empty{})
	badProto, _ := proto.NewRequest("r1", proto.MethodHello, proto.HelloParams{Protocol: 99})
	goodHello, _ := proto.NewRequest("r2", proto.MethodHello, proto.HelloParams{Protocol: proto.Version})
	perms, _ := proto.NewRequest("r3", proto.MethodPermissionsStatus, proto.Empty{})
	focus, _ := proto.NewRequest("r4", proto.MethodTextFocus, proto.Empty{})
	shutdown, _ := proto.NewRequest("r5", proto.MethodShutdown, proto.Empty{})

	msgs := runRequests(t, reqBeforeHello, badProto, goodHello, perms, focus, shutdown)
	if len(msgs) != 6 {
		t.Fatalf("got %d responses, want 6", len(msgs))
	}
	if msgs[0].Error == nil || msgs[0].Error.Code != proto.CodeNotInitialized {
		t.Errorf("before hello: got %+v, want not_initialized", msgs[0].Error)
	}
	if msgs[1].Error == nil || msgs[1].Error.Code != proto.CodeProtocolMismatch {
		t.Errorf("bad protocol: got %+v, want protocol_mismatch", msgs[1].Error)
	}
	var helloRes proto.HelloResult
	if err := json.Unmarshal(msgs[2].Result, &helloRes); err != nil {
		t.Fatalf("unmarshal hello: %v", err)
	}
	if helloRes.Protocol != proto.Version || len(helloRes.Methods) < 25 {
		t.Errorf("unexpected hello result: %+v", helloRes)
	}
	if msgs[3].Error != nil || msgs[4].Error != nil || msgs[5].Error != nil {
		t.Errorf("unexpected errors after hello: %+v %+v %+v", msgs[3].Error, msgs[4].Error, msgs[5].Error)
	}
}

func TestCaptureDevicesFromSources(t *testing.T) {
	sources := []pactlSource{
		{
			Name:        "alsa_output.pci.analog-stereo.monitor",
			Description: "Monitor of Built-in Audio",
			MonitorOf:   "alsa_output.pci.analog-stereo",
		},
		{
			Name:        "alsa_input.usb-Blue_Yeti.mono-fallback",
			Description: "Blue Yeti USB",
			Properties:  map[string]string{"device.bus": "usb"},
		},
		{
			Name:        "alsa_input.pci.analog-stereo",
			Description: "Built-in Mic",
		},
	}
	sources[1].SampleSpec.Channels = 1
	sources[1].SampleSpec.Rate = 48000

	devs := captureDevicesFromSources(sources, "alsa_input.usb-Blue_Yeti.mono-fallback")
	if len(devs) != 2 {
		t.Fatalf("got %d devices (monitors should be excluded), want 2", len(devs))
	}
	if !devs[0].Default || devs[0].Transport != "usb" || devs[0].Name != "Blue Yeti USB" {
		t.Errorf("unexpected first device: %+v", devs[0])
	}
	if devs[1].Default || devs[1].Transport != "builtin" {
		t.Errorf("unexpected second device: %+v", devs[1])
	}
}

func TestPCMMetrics(t *testing.T) {
	buf := make([]byte, 3200) // 100ms @ 16kHz
	for i := 0; i < 1600; i++ {
		sample := int16(16384 * math.Sin(2*math.Pi*float64(i)/32.0))
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(sample))
	}
	rms, peak, db := pcmMetrics(buf)
	if rms <= 0.3 || peak < 0.49 || db < -7 || db > -5 {
		t.Errorf("unexpected pcmMetrics: rms=%v peak=%v db=%v", rms, peak, db)
	}
}

func TestHotkeyRecognizerLongPressAndCancel(t *testing.T) {
	rec := newHotkeyRecognizer()
	esc := 53
	rec.configure(proto.HotkeyConfigureParams{
		Generation: 3,
		Active:     true,
		Bindings: []proto.HotkeyBinding{{
			ID:        "transcribe/0",
			Modifiers: map[string]string{proto.ModOption: proto.SideRight},
			Behavior:  proto.BehaviorLongPress,
		}},
		Cancel: &proto.HotkeyBinding{
			ID:        proto.HotkeyCancel,
			Modifiers: map[string]string{},
			Key:       &esc,
			Behavior:  proto.BehaviorTap,
		},
	})

	t0 := time.Unix(1000, 0)
	downEvs := rec.process(keyEvent{macKey: -1, mod: proto.ModOption, side: proto.SideRight, pressed: true, at: t0}, 10)
	if len(downEvs) != 1 || downEvs[0].Binding != "transcribe/0" || downEvs[0].Phase != proto.PhaseDown || downEvs[0].Generation != 3 {
		t.Fatalf("unexpected down events: %+v", downEvs)
	}
	upEvs := rec.process(keyEvent{macKey: -1, mod: proto.ModOption, side: proto.SideRight, pressed: false, at: t0.Add(420 * time.Millisecond)}, 430)
	if len(upEvs) != 1 || upEvs[0].Phase != proto.PhaseUp || upEvs[0].HeldMS < 400 {
		t.Fatalf("unexpected up events: %+v", upEvs)
	}
	cancelEvs := rec.process(keyEvent{macKey: esc, pressed: true, at: t0.Add(500 * time.Millisecond)}, 510)
	if len(cancelEvs) != 1 || cancelEvs[0].Binding != proto.HotkeyCancel || cancelEvs[0].Phase != proto.PhaseTrigger {
		t.Fatalf("unexpected cancel events: %+v", cancelEvs)
	}
}

func TestPortalSignalAndClipboardHelpers(t *testing.T) {
	line := "/org/freedesktop/portal/desktop: org.freedesktop.portal.GlobalShortcuts.Activated (objectpath '/org/freedesktop/portal/desktop/session/1', 'transcribe/0', uint64 1234, {})"
	id, phase := parsePortalShortcutSignal(line)
	if id != "transcribe/0" || phase != proto.PhaseDown {
		t.Errorf("parsePortalShortcutSignal = (%q, %q), want (transcribe/0, down)", id, phase)
	}
	if got := pickImageMime("text/plain\nimage/png\n"); got != "" {
		t.Errorf("rich text with image should return empty mime, got %q", got)
	}
	if got := pickImageMime("image/png\nimage/jpeg\n"); got != "image/jpeg" {
		t.Errorf("expected image/jpeg, got %q", got)
	}
	if !isTerminalApp(proto.App{BundleID: "org.gnome.Ptyxis"}) || isTerminalApp(proto.App{BundleID: "firefox"}) {
		t.Errorf("isTerminalApp classification mismatch")
	}
}

func TestParseDesktopEntry(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "sample.desktop")
	content := "[Desktop Entry]\nType=Application\nName=Firefox Web Browser\nNoDisplay=false\n"
	if err := os.WriteFile(fp, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	name, hidden := parseDesktopEntry(fp)
	if name != "Firefox Web Browser" || hidden {
		t.Errorf("parseDesktopEntry = (%q, %v)", name, hidden)
	}
}
