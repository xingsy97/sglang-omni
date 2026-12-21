//go:build linux

package omni

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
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

// TestCudaBridgeProxyAndEnergyVAD exercises the staged build-omni-cuda.sh
// wrappers in sglang-proxy mode against a real HTTP upstream:
//   - Verifies MLX->CUDA repo auto-mapping (Qwen3-ASR-1.7B-8bit -> Qwen/Qwen3-ASR-1.7B)
//   - Verifies multipart WAV RIFF/WAVE payload, language, and prompt forwarding
//   - Delays upstream by 650ms so 250ms SSE keepalive heartbeats must fire
//   - Verifies upstream HTTP 500 error propagation without killing the bridge
//   - Verifies non-mock energy VAD speech vs silence segmentation (timestamps + WS)
func TestCudaBridgeProxyAndEnergyVAD(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	stageScript, err := filepath.Abs("../../scripts/build-omni-cuda.sh")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stageScript); err != nil {
		t.Skip("build-omni-cuda.sh not found:", err)
	}

	var failNext atomic.Bool
	var gotModel, gotLang, gotPrompt string
	var gotWAVLen int
	var gotRIFF bool

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		if failNext.Load() {
			http.Error(w, "simulated cuda oom", http.StatusInternalServerError)
			return
		}
		if err := r.ParseMultipartForm(16 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotModel = r.FormValue("model")
		gotLang = r.FormValue("language")
		gotPrompt = r.FormValue("prompt")
		f, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer f.Close()
		wav, _ := io.ReadAll(f)
		gotWAVLen = len(wav)
		gotRIFF = len(wav) > 44 && string(wav[:4]) == "RIFF" && string(wav[8:12]) == "WAVE"

		// Delay 650ms so voxt_cuda_server.py emits >= 2 SSE heartbeats (250ms period).
		select {
		case <-time.After(650 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"text":     "Proxy CUDA transcription verified",
			"language": "Chinese",
		})
	}))
	defer upstream.Close()

	// Stage all 8 CUDA wrappers using the real build-omni-cuda.sh script.
	omniDir := t.TempDir()
	cmd := exec.Command("bash", stageScript, "--out", omniDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build-omni-cuda.sh failed: %v\n%s", err, string(out))
	}

	t.Setenv(EnvRuntime, omniDir)
	t.Setenv("VOXT_CUDA_BACKEND", "sglang-proxy")
	t.Setenv("VOXT_CUDA_BACKEND_URL", upstream.URL)

	located, err := Locate("")
	if err != nil {
		t.Fatalf("Locate via %s: %v", EnvRuntime, err)
	}

	// Use an MLX-style cache path to verify automatic MLX->CUDA repo resolution.
	mlxModelDir := filepath.Join(t.TempDir(), "models--mlx-community--Qwen3-ASR-1.7B-8bit", "snapshots", "main")
	if err := os.MkdirAll(mlxModelDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mlxModelDir, "config.json"), []byte(`{"model_type":"qwen3_asr"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	rt := NewRuntime(Config{
		Binary:       located,
		StartTimeout: 15 * time.Second,
		IdleTimeout:  -1,
	})
	defer rt.Close()

	// Synthesize [0.5s silence + 0.8s 440Hz tone + 0.6s silence] at 16kHz PCM16.
	totalSamples := 16000 * 19 / 10
	pcm := make([]byte, totalSamples*2)
	for i := 8000; i < 20800; i++ {
		s := int16(10000 * math.Sin(2*math.Pi*440.0*float64(i)/16000.0))
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(s))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	// 1) Proxy ASR + slow-upstream SSE heartbeat + MLX->CUDA model mapping + WAV check.
	asrClient, err := NewASR(rt, ASRAccurate, mlxModelDir)
	if err != nil {
		t.Fatalf("NewASR: %v", err)
	}
	res, err := asrClient.Transcribe(ctx, asr.FileRequest{
		Audio:      pcm,
		Format:     "pcm",
		SampleRate: 16000,
		Lang:       "zh",
		Hints:      []string{"sglang-omni", "Wayland"},
		Prompt:     "Ubuntu Wayland CUDA test",
	})
	if err != nil {
		t.Fatalf("proxy ASR.Transcribe: %v", err)
	}
	if res.Text != "Proxy CUDA transcription verified" {
		t.Fatalf("proxy text = %q", res.Text)
	}
	if gotModel != "Qwen/Qwen3-ASR-1.7B" {
		t.Fatalf("MLX->CUDA mapped model = %q, want Qwen/Qwen3-ASR-1.7B", gotModel)
	}
	if !gotRIFF || gotWAVLen < len(pcm)+44 {
		t.Fatalf("invalid WAV forwarded: riff=%v len=%d want>=%d", gotRIFF, gotWAVLen, len(pcm)+44)
	}
	if gotLang == "" || !strings.Contains(gotPrompt, "Wayland") {
		t.Fatalf("expected lang & prompt forwarded, got lang=%q prompt=%q", gotLang, gotPrompt)
	}

	// 2) Upstream HTTP 500 error propagation (server stays healthy afterwards).
	failNext.Store(true)
	if _, err := asrClient.Transcribe(ctx, asr.FileRequest{
		Audio: pcm[:6400], Format: "pcm", SampleRate: 16000,
	}); err == nil {
		t.Fatalf("expected error on upstream HTTP 500, got nil")
	}
	failNext.Store(false)

	// 3) Real non-mock energy VAD speech vs silence segmentation.
	vadClient, err := NewVAD(rt, t.TempDir())
	if err != nil {
		t.Fatalf("NewVAD: %v", err)
	}
	segs, err := vadClient.Speech(ctx, pcm, 16000)
	if err != nil {
		t.Fatalf("VAD.Speech: %v", err)
	}
	if len(segs) != 1 {
		t.Fatalf("expected 1 speech segment in [0.5s..1.3s], got %+v", segs)
	}
	if segs[0].Start < 6400 || segs[0].Start > 9600 ||
		segs[0].End < 19200 || segs[0].End > 22400 {
		t.Fatalf("unexpected speech sample bounds %+v (want ~8000..20800)", segs[0])
	}

	// 4) Streaming VAD WebSocket: silence chunk -> low prob, voiced chunk -> high prob.
	stream, err := vadClient.Open(ctx)
	if err != nil {
		t.Fatalf("VAD.Open: %v", err)
	}
	defer stream.Close()
	silProbs, err := stream.Feed(pcm[:512*2])
	if err != nil || len(silProbs) == 0 || silProbs[0] >= 0.3 {
		t.Fatalf("silence chunk prob = (%v, %v), want < 0.3", silProbs, err)
	}
	voiceProbs, err := stream.Feed(pcm[9000*2 : (9000+512)*2])
	if err != nil || len(voiceProbs) == 0 || voiceProbs[0] < 0.5 {
		t.Fatalf("voiced chunk prob = (%v, %v), want >= 0.5", voiceProbs, err)
	}
}
