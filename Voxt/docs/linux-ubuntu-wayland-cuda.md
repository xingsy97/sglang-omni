# Voxt on Ubuntu LTS (GNOME Wayland + PipeWire + NVIDIA CUDA)

This branch (`feat/linux-ubuntu-wayland-cuda`) adds Linux desktop and local NVIDIA CUDA speech runtime support targeting the latest **Ubuntu LTS** desktop environment (**GNOME on Wayland + PipeWire + xdg-desktop-portal**).

## Architecture

1. **Pure-Go App + GTK3/WebKitGTK UI (`Voxt/app`, `third_party/mygo/internal/linux`)**
   - Compiles with `GOOS=linux CGO_ENABLED=0 go build ./app`.
   - Linux shims added in `internal/macx/{proc,peer,macx}_linux.go`, `internal/permission/system_linux.go`, and `internal/secrets/secrets_linux.go` (Ubuntu GNOME Keyring via `secret-tool`).

2. **Ubuntu LTS GNOME Wayland Helper (`Voxt/helper-linux/`)**
   - Zero-CGO Go binary speaking Helper protocol 1 over stdin/stdout JSON lines.
   - **Audio (`audio_linux.go`, `capture_linux.go`, `output_linux.go`)**: PipeWire / `pipewire-pulse` (`pactl`, `parec` / `pw-record`) for 16 kHz mono PCM16 mic capture, PipeWire monitor-sink system audio loopback for meetings, output mute with crash-recovery journal, and active mic-user detection.
   - **Global Hotkeys (`hotkey_linux.go`, `hotkey_recognizer_linux.go`)**: Dual-channel engine supporting `org.freedesktop.portal.GlobalShortcuts` (`Activated`/`Deactivated`) out of the box, plus optional `/dev/input/event*` (`evdev`) for single-modifier Push-to-Talk (e.g. Right Alt) when the user is in the `input` group.
   - **Clipboard & Text Injection (`clipboard_linux.go`, `uinput_linux.go`, `textio_linux.go`)**: Wayland `wl-copy` / `wl-paste` (clipboard + Primary Selection + image capture), pure-Go `/dev/uinput` virtual keyboard (with `wtype` / `ydotool` fallback), automatic terminal detection (`Ctrl+Shift+V` for GNOME Terminal / Ptyxis / Kitty / Alacritty), and clipboard save/restore.

3. **Local NVIDIA CUDA Speech Runtime (`sglang_omni/serve/voxt_cuda_server.py`)**
   - Implements Voxt's exact supervised server protocol (`--supervised`, JSON `ready` event on stdout, stdin `shutdown`/EOF exit) and all 5 HTTP/WebSocket endpoints (`/health`, `/v1/audio/transcriptions` SSE, `/v1/realtime` WS, `/v1/vad/speech_timestamps`, `/v1/vad/stream` WS).
   - Automatically maps Voxt's macOS MLX catalog repo names (`mlx-community/Qwen3-ASR-1.7B-8bit`, etc.) to official CUDA HuggingFace checkpoints (`Qwen/Qwen3-ASR-1.7B`, `openai/whisper-large-v3-turbo`, `OpenMOSS-Team/MOSS-Transcribe-Diarize`, etc.).
   - Supports direct PyTorch CUDA loading (`--backend hf-cuda`), proxying to a running `sglang-omni` CUDA server (`--backend sglang-proxy` / `VOXT_CUDA_BACKEND_URL`), or deterministic mock testing (`--backend mock`).

## Quick Install (GitHub Release `.deb` / `.tar.gz`)

### Option 1: Ubuntu / Debian `.deb` package (recommended)

```bash
# Download voxt_<version>_amd64.deb from GitHub Releases, then install with apt
# so GTK3, WebKitGTK, PipeWire, wl-clipboard, and libsecret are resolved automatically:
sudo apt update
sudo apt install -y ./voxt_*_amd64.deb

# One-time setup for local NVIDIA CUDA speech models (installs isolated PyTorch +
# qwen-asr + transformers into ~/.local/share/voxt/cuda-venv; auto-discovered by Voxt):
voxt-setup-cuda

# Launch the desktop app (or find "Voxt" in GNOME Applications):
voxt

# Or run the headless HTTP API server without opening a GUI window:
voxt serve --listen 127.0.0.1:18765 --token "your-secret-token"
```

Uninstall with `sudo apt remove voxt`.

### Option 2: Portable `.tar.gz` bundle (no root required / any distro)

```bash
tar -xzf Voxt-*-linux-amd64.tar.gz
cd Voxt-*-linux-amd64
./voxt              # run directly in-place (helper, SQLite lib, and CUDA runtime are bundled)
./install-user.sh   # or install into ~/.local with a GNOME desktop launcher
```

## Ubuntu LTS System Prerequisites

```bash
sudo apt update
sudo apt install -y \
  libgtk-3-0 libwebkit2gtk-4.1-0 \
  pipewire-pulse pulseaudio-utils \
  wl-clipboard libsecret-tools \
  xdg-desktop-portal xdg-desktop-portal-gnome
```

Optional one-time `udev` rule for single-modifier Push-to-Talk (`evdev`) and zero-popup Wayland paste (`uinput`):

```bash
sudo usermod -aG input "$USER"
echo 'KERNEL=="uinput", GROUP="input", MODE="0660", OPTIONS+="static_node=uinput"' | \
  sudo tee /etc/udev/rules.d/99-voxt-uinput.rules
sudo udevadm control --reload-rules && sudo udevadm trigger
```

## Build & Run on Ubuntu LTS + CUDA

```bash
cd Voxt
./scripts/build-linux.sh

# Option A: Proxy to an already-running sglang-omni CUDA server
export VOXT_CUDA_BACKEND=sglang-proxy
export VOXT_CUDA_BACKEND_URL=http://127.0.0.1:8000

# Option B: Let Voxt supervise local CUDA PyTorch / Silero VAD workers directly
export VOXT_CUDA_BACKEND=hf-cuda

VOXTNEW_HELPER="$PWD/build/linux-amd64/voxtnew-helper" \
VOXTNEW_OMNI_RUNTIME="$PWD/build/linux-amd64/omni" \
./build/linux-amd64/voxt
```
