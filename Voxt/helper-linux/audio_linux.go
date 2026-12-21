//go:build linux

package main

import (
	"encoding/binary"
	"encoding/json"
	"math"
	"os/exec"
	"strconv"
	"strings"

	"github.com/sgl-project/sglang-omni/Voxt/internal/helper/proto"
)

type pactlSource struct {
	Index       uint32 `json:"index"`
	Name        string `json:"name"`
	Description string `json:"description"`
	MonitorOf   string `json:"monitor_of"`
	SampleSpec  struct {
		Channels int `json:"channels"`
		Rate     int `json:"rate"`
	} `json:"sample_spec"`
	Properties map[string]string `json:"properties"`
}

func listPipeWireSources() ([]pactlSource, string, error) {
	defaultSrc := ""
	if out, err := exec.Command("pactl", "get-default-source").Output(); err == nil {
		defaultSrc = strings.TrimSpace(string(out))
	}
	out, err := exec.Command("pactl", "--format=json", "list", "sources").Output()
	if err == nil {
		var sources []pactlSource
		if json.Unmarshal(out, &sources) == nil {
			return sources, defaultSrc, nil
		}
	}
	// Fallback to plain text pactl list short sources for older pulse clients.
	shortOut, err := exec.Command("pactl", "list", "short", "sources").Output()
	if err != nil {
		return nil, defaultSrc, err
	}
	var sources []pactlSource
	for _, line := range strings.Split(strings.TrimSpace(string(shortOut)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		idx, _ := strconv.ParseUint(fields[0], 10, 32)
		ch, rate := parseShortSampleSpec(fields[3])
		sources = append(sources, pactlSource{
			Index:       uint32(idx),
			Name:        fields[1],
			Description: fields[1],
			SampleSpec: struct {
				Channels int `json:"channels"`
				Rate     int `json:"rate"`
			}{Channels: ch, Rate: rate},
		})
	}
	return sources, defaultSrc, nil
}

func parseShortSampleSpec(spec string) (channels, rate int) {
	channels, rate = 1, 48000
	// Example: s16le 2ch 48000Hz (or joined tokens)
	for _, tok := range strings.Fields(spec) {
		if strings.HasSuffix(tok, "ch") {
			if n, err := strconv.Atoi(strings.TrimSuffix(tok, "ch")); err == nil && n > 0 {
				channels = n
			}
		}
		if strings.HasSuffix(tok, "Hz") {
			if n, err := strconv.Atoi(strings.TrimSuffix(tok, "Hz")); err == nil && n > 0 {
				rate = n
			}
		}
	}
	return channels, rate
}

func classifySourceTransport(src pactlSource) string {
	bus := strings.ToLower(src.Properties["device.bus"])
	name := strings.ToLower(src.Name)
	switch {
	case strings.Contains(bus, "usb") || strings.Contains(name, "usb"):
		return "usb"
	case strings.Contains(bus, "bluetooth") || strings.Contains(name, "bluez"):
		return "bluetooth"
	case strings.Contains(name, "virtual") || strings.Contains(name, "null"):
		return "virtual"
	default:
		return "builtin"
	}
}

func captureDevicesFromSources(sources []pactlSource, defaultSrc string) []proto.CaptureDevice {
	out := make([]proto.CaptureDevice, 0, len(sources))
	for _, src := range sources {
		if src.MonitorOf != "" || strings.HasSuffix(src.Name, ".monitor") {
			continue
		}
		name := strings.TrimSpace(src.Description)
		if name == "" {
			name = src.Name
		}
		ch := src.SampleSpec.Channels
		if ch <= 0 {
			ch = 1
		}
		rate := src.SampleSpec.Rate
		if rate <= 0 {
			rate = 48000
		}
		out = append(out, proto.CaptureDevice{
			ID:         src.Name,
			Name:       name,
			Channels:   ch,
			SampleRate: rate,
			Default:    src.Name == defaultSrc,
			Transport:  classifySourceTransport(src),
		})
	}
	if len(out) > 0 && !anyDefaultDevice(out) {
		out[0].Default = true
	}
	return out
}

func anyDefaultDevice(devs []proto.CaptureDevice) bool {
	for _, d := range devs {
		if d.Default {
			return true
		}
	}
	return false
}

func defaultMonitorSource() (id, name string, rate, ch int) {
	rate, ch = 48000, 2
	if out, err := exec.Command("pactl", "get-default-sink").Output(); err == nil {
		sink := strings.TrimSpace(string(out))
		if sink != "" {
			return sink + ".monitor", "System Audio (" + sink + ")", rate, ch
		}
	}
	sources, _, err := listPipeWireSources()
	if err == nil {
		for _, src := range sources {
			if src.MonitorOf != "" || strings.HasSuffix(src.Name, ".monitor") {
				desc := src.Description
				if desc == "" {
					desc = src.Name
				}
				return src.Name, desc, max(src.SampleSpec.Rate, 16000), max(src.SampleSpec.Channels, 1)
			}
		}
	}
	return "@DEFAULT_MONITOR@", "System Audio", rate, ch
}

// pcmMetrics returns linear RMS, linear peak, and peak in dBFS for mono PCM16LE.
func pcmMetrics(pcm []byte) (rms, peak, peakDBFS float64) {
	n := len(pcm) / 2
	if n == 0 {
		return 0, 0, -120
	}
	var sum float64
	for i := 0; i < n; i++ {
		v := math.Abs(float64(int16(binary.LittleEndian.Uint16(pcm[i*2:]))) / 32768.0)
		sum += v * v
		if v > peak {
			peak = v
		}
	}
	rms = math.Sqrt(sum / float64(n))
	if peak <= 1e-6 {
		return rms, peak, -120
	}
	return rms, peak, 20 * math.Log10(peak)
}
