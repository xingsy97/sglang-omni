package httpapi

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/sgl-project/sglang-omni/Voxt/internal/asr"
)

// DecodeAudioBytes converts uploaded audio bytes to Voxt's canonical PCM format
// (16-bit signed little-endian, mono, asr.SampleRate Hz). WAV and raw PCM16 are
// decoded directly in Go; other formats (m4a, mp3, ogg, mp4, flac, webm, ...)
// delegate to fallback when provided.
func DecodeAudioBytes(
	ctx context.Context,
	filename, contentType string,
	data []byte,
	fallback func(ctx context.Context, filename, contentType string, data []byte) ([]byte, error),
) ([]byte, error) {
	if len(data) == 0 {
		return nil, NewError(http.StatusBadRequest, "empty_audio", "audio payload is empty")
	}
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(filename)))
	ct := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))

	if ct == "audio/pcm" || ct == "audio/l16" || ext == ".pcm" || ext == ".raw" {
		if len(data)%2 != 0 {
			return nil, NewError(http.StatusBadRequest, "invalid_pcm", "raw PCM16 byte length must be even")
		}
		return data, nil
	}

	if pcm, rate, channels, err := asr.ReadWAV(data); err == nil {
		mono := pcm16Mono(asr.SampleRate, pcm, rate, channels)
		if len(mono) == 0 {
			return nil, NewError(http.StatusBadRequest, "empty_audio", "WAV file contains no audio samples")
		}
		return mono, nil
	}

	if fallback != nil {
		pcm, err := fallback(ctx, filename, contentType, data)
		if err != nil {
			var ae *APIError
			if errors.As(err, &ae) {
				return nil, ae
			}
			return nil, NewError(http.StatusBadRequest, "unsupported_audio", fmt.Sprintf("could not decode audio: %v", err))
		}
		if len(pcm) == 0 {
			return nil, NewError(http.StatusBadRequest, "empty_audio", "decoded audio contains no samples")
		}
		return pcm, nil
	}

	return nil, NewError(http.StatusBadRequest, "unsupported_audio", "audio must be a valid WAV or raw 16 kHz mono PCM16 payload")
}

// pcm16Mono downmixes channels and linearly resamples 16-bit LE PCM to target Hz.
func pcm16Mono(target int, pcm []byte, rate, channels int) []byte {
	if channels <= 0 {
		channels = 1
	}
	if rate <= 0 {
		rate = target
	}
	frames := len(pcm) / (2 * channels)
	if frames == 0 {
		return nil
	}
	if frames == 1 {
		out := make([]byte, 2)
		copy(out, pcm[:2])
		return out
	}
	mono := make([]int16, frames)
	for i := range mono {
		sum := 0
		for ch := 0; ch < channels; ch++ {
			sum += int(int16(binary.LittleEndian.Uint16(pcm[(i*channels+ch)*2:])))
		}
		mono[i] = int16(sum / channels)
	}
	if rate == target {
		out := make([]byte, len(mono)*2)
		for i, sample := range mono {
			binary.LittleEndian.PutUint16(out[i*2:], uint16(sample))
		}
		return out
	}
	n := int(int64(frames) * int64(target) / int64(rate))
	if n <= 0 {
		return nil
	}
	out := make([]byte, n*2)
	step := float64(rate) / float64(target)
	for i := 0; i < n; i++ {
		x := float64(i) * step
		j := int(x)
		if j+1 >= frames {
			j = frames - 2
			x = float64(j)
		}
		if j < 0 {
			j = 0
		}
		frac := x - float64(j)
		v := float64(mono[j])*(1-frac) + float64(mono[j+1])*frac
		binary.LittleEndian.PutUint16(out[i*2:], uint16(int16(v)))
	}
	return out
}
