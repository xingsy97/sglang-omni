//go:build linux

package omni

import (
	"context"
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sgl-project/sglang-omni/Voxt/internal/asr"
)

// TestCudaBridgeServerRoundtrip verifies that Voxt's real omni.Runtime supervisor
// starts sglang_omni/serve/voxt_cuda_server.py, completes the stdout ready
// handshake, runs VAD Speech + streaming VAD + Final SSE transcription +
// Realtime WebSocket transcription, and shuts down cleanly over stdin.
func TestCudaBridgeServerRoundtrip(t *testing.T) {
	pythonBin, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	script, err := filepath.Abs("../../../sglang_omni/serve/voxt_cuda_server.py")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(script); err != nil {
		t.Skip("voxt_cuda_server.py not found:", err)
	}

	rtDir := t.TempDir()
	binDir := filepath.Join(rtDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wrapper := "#!/bin/sh\nexec " + pythonBin + " " + script + " --backend mock \"$@\"\n"
	for _, name := range []string{"qwen3_asr_server", "silero_vad_server"} {
		p := filepath.Join(binDir, name)
		if err := os.WriteFile(p, []byte(wrapper), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	modelDir := t.TempDir()
	rt := NewRuntime(Config{
		Binary:       filepath.Join(binDir, "qwen3_asr_server"),
		StartTimeout: 15 * time.Second,
		IdleTimeout:  -1,
	})
	defer rt.Close()

	// Build 0.4s of 16kHz mono PCM16 sine wave (loud enough for speech detection).
	pcm := make([]byte, 6400*2)
	for i := 0; i < 6400; i++ {
		s := int16(12000 * math.Sin(2*math.Pi*float64(i)/32.0))
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(s))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// 1. Silero VAD offline timestamps + WebSocket stream.
	vadClient, err := NewVAD(rt, modelDir)
	if err != nil {
		t.Fatalf("NewVAD: %v", err)
	}
	segs, err := vadClient.Speech(ctx, pcm, 16000)
	if err != nil {
		t.Fatalf("VAD.Speech: %v", err)
	}
	if len(segs) == 0 {
		t.Fatalf("expected speech timestamps for sine wave, got empty")
	}
	stream, err := vadClient.Open(ctx)
	if err != nil {
		t.Fatalf("VAD.Open: %v", err)
	}
	probs, err := stream.Feed(pcm[:512*2])
	stream.Close()
	if err != nil || len(probs) == 0 || probs[0] < 0.5 {
		t.Fatalf("VAD stream Feed = (%v, %v), want prob >= 0.5", probs, err)
	}

	// 2. ASR Final SSE transcription.
	asrClient, err := NewASR(rt, ASRAccurate, modelDir)
	if err != nil {
		t.Fatalf("NewASR: %v", err)
	}
	res, err := asrClient.Transcribe(ctx, asr.FileRequest{
		Audio:      pcm,
		Format:     "pcm",
		SampleRate: 16000,
		Lang:       "zh",
	})
	if err != nil {
		t.Fatalf("ASR.Transcribe: %v", err)
	}
	if !strings.Contains(res.Text, "cuda-mock:qwen3_asr") {
		t.Errorf("unexpected Final text: %q", res.Text)
	}

	// 3. ASR Realtime WebSocket streaming.
	live, err := asrClient.Open(ctx, asr.StreamRequest{
		SampleRate: 16000,
		Lang:       "zh",
		LiveResult: true,
	})
	if err != nil {
		t.Fatalf("ASR.Open: %v", err)
	}
	defer live.Close()
	if err := live.Send(pcm); err != nil {
		t.Fatalf("live.Send: %v", err)
	}
	if err := live.Finish(); err != nil {
		t.Fatalf("live.Finish: %v", err)
	}
	var gotFinal string
	for ev := range live.Events() {
		if ev.Err != nil {
			t.Fatalf("live event error: %v", ev.Err)
		}
		if ev.Kind == asr.EventFinal {
			gotFinal = ev.Text
		}
	}
	if !strings.Contains(gotFinal, "cuda-mock:qwen3_asr") {
		t.Errorf("unexpected live final text: %q", gotFinal)
	}
}
