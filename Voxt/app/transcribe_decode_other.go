//go:build !darwin

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/sgl-project/sglang-omni/Voxt/internal/asr"
)

// decodeAudio is the file's sound as Voxt's PCM (16-bit, mono, 16 kHz).
// WAV files are decoded natively in Go; other formats (m4a, mp3, ogg, flac,
// webm, mp4) fall back to ffmpeg when installed on the system.
func decodeAudio(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if pcm, rate, channels, wavErr := asr.ReadWAV(data); wavErr == nil {
		return pcm16Mono(asr.SampleRate, pcm, rate, channels), nil
	} else if ffmpegPath, lookErr := exec.LookPath("ffmpeg"); lookErr == nil {
		return decodeAudioWithFFmpeg(ffmpegPath, path)
	} else {
		ext := strings.TrimPrefix(filepath.Ext(path), ".")
		if ext == "" {
			ext = "this"
		}
		return nil, fmt.Errorf("Voxt reads WAV files natively on this platform (install ffmpeg for %s): %v", ext, wavErr)
	}
}

func decodeAudioWithFFmpeg(ffmpegPath, path string) ([]byte, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(ffmpegPath,
		"-v", "error",
		"-i", abs,
		"-f", "s16le",
		"-acodec", "pcm_s16le",
		"-ac", "1",
		"-ar", strconv.Itoa(asr.SampleRate),
		"pipe:1",
	)
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			return nil, fmt.Errorf("ffmpeg could not decode audio (%s)", strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, fmt.Errorf("ffmpeg could not decode audio: %w", err)
	}
	return out, nil
}
