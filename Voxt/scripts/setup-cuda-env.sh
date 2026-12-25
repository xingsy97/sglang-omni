#!/usr/bin/env bash
set -euo pipefail

# One-command installer for Voxt's isolated Linux CUDA speech runtime.
# Creates ~/.local/share/voxt/cuda-venv (automatically discovered by Voxt's
# omni/bin/* wrappers without needing any environment variables).

VENV_DIR="${VOXT_CUDA_VENV:-${XDG_DATA_HOME:-$HOME/.local/share}/voxt/cuda-venv}"
FORCE_CPU=false
CUDA_INDEX=""
CHECK_ONLY=false
PYTHON_BASE="${VOXT_SETUP_PYTHON:-python3}"

usage() {
  cat <<'EOF'
Usage: voxt-setup-cuda [options]

Install or inspect Voxt's isolated Linux PyTorch CUDA speech runtime
(supports Qwen3-ASR, MOSS-Transcribe-Diarize, Whisper, and Silero VAD).

Options:
  --venv <dir>        Target virtualenv directory (default: ~/.local/share/voxt/cuda-venv)
  --python <bin>      Base Python interpreter for creating the venv (default: python3)
  --cuda-index <url>  Explicit PyTorch wheel index URL (e.g. https://download.pytorch.org/whl/cu128)
  --cpu               Install CPU-only PyTorch instead of NVIDIA CUDA wheels
  --check             Only check which Python/PyTorch/CUDA environment Voxt will use
  -h, --help          Show this help message
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --venv)
      VENV_DIR="$2"
      shift 2
      ;;
    --python)
      PYTHON_BASE="$2"
      shift 2
      ;;
    --cuda-index)
      CUDA_INDEX="$2"
      shift 2
      ;;
    --cpu)
      FORCE_CPU=true
      shift
      ;;
    --check)
      CHECK_ONLY=true
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

SCRIPT_PATH="${BASH_SOURCE[0]}"
if command -v readlink >/dev/null 2>&1; then
  SCRIPT_PATH="$(readlink -f "${SCRIPT_PATH}" 2>/dev/null || printf '%s' "${SCRIPT_PATH}")"
fi
SELF_DIR="$(cd "$(dirname "${SCRIPT_PATH}")" && pwd)"

if [[ "${CHECK_ONLY}" == "true" ]]; then
  RESOLVER="${SELF_DIR}/resolve-python.sh"
  if [[ -x "${RESOLVER}" ]]; then
    PY="$("${RESOLVER}")"
  else
    PY="${VOXT_CUDA_PYTHON:-${VENV_DIR}/bin/python}"
    [[ -x "${PY}" ]] || PY="$(command -v python3)"
  fi
  echo "Selected Python: ${PY}"
  "${PY}" - <<'PY'
import importlib.util, sys
print("Python version:", sys.version.split()[0])
for mod in ("torch", "torchaudio", "transformers", "qwen_asr", "soundfile", "silero_vad"):
    ok = importlib.util.find_spec(mod) is not None
    print(f"  {mod:14s}: {'OK' if ok else 'MISSING'}")
try:
    import torch
    print("CUDA available :", torch.cuda.is_available())
    if torch.cuda.is_available():
        print("CUDA device    :", torch.cuda.get_device_name(0))
except Exception as exc:
    print("torch check    :", exc)
PY
  exit 0
fi

detect_torch_index() {
  if [[ -n "${CUDA_INDEX}" ]]; then
    echo "${CUDA_INDEX}"
    return
  fi
  if [[ "${FORCE_CPU}" == "true" ]]; then
    echo "https://download.pytorch.org/whl/cpu"
    return
  fi
  if ! command -v nvidia-smi >/dev/null 2>&1; then
    echo "==> nvidia-smi not found; falling back to CPU PyTorch wheels (pass --cuda-index to override)" >&2
    echo "https://download.pytorch.org/whl/cpu"
    return
  fi
  local cuda_ver
  cuda_ver="$(nvidia-smi 2>/dev/null | sed -n 's/.*CUDA Version:[[:space:]]*\([0-9][0-9]*\.[0-9][0-9]*\).*/\1/p' | head -1 || true)"
  echo "==> Detected NVIDIA GPU (driver CUDA Version: ${cuda_ver:-unknown})" >&2
  local major="${cuda_ver%%.*}"
  local minor="${cuda_ver#*.}"
  minor="${minor%%.*}"
  if [[ "${major:-0}" -ge 13 ]] || { [[ "${major:-0}" -eq 12 ]] && [[ "${minor:-0}" -ge 8 ]]; }; then
    echo "https://download.pytorch.org/whl/cu128"
  elif [[ "${major:-0}" -eq 12 ]] && [[ "${minor:-0}" -ge 6 ]]; then
    echo "https://download.pytorch.org/whl/cu126"
  elif [[ "${major:-0}" -eq 12 ]] && [[ "${minor:-0}" -ge 4 ]]; then
    echo "https://download.pytorch.org/whl/cu124"
  elif [[ "${major:-0}" -eq 12 ]]; then
    echo "https://download.pytorch.org/whl/cu121"
  else
    echo "https://download.pytorch.org/whl/cu124"
  fi
}

TORCH_INDEX="$(detect_torch_index)"
echo "==> Target runtime virtualenv: ${VENV_DIR}"
echo "==> PyTorch wheel index      : ${TORCH_INDEX}"

mkdir -p "$(dirname "${VENV_DIR}")"

if command -v uv >/dev/null 2>&1; then
  echo "==> Creating virtualenv with uv"
  uv venv --python "${PYTHON_BASE}" "${VENV_DIR}"
  VENV_PY="${VENV_DIR}/bin/python"
  echo "==> Installing PyTorch & audio stack via uv pip"
  uv pip install --python "${VENV_PY}" --index-url "${TORCH_INDEX}" torch torchaudio
  uv pip install --python "${VENV_PY}" -U transformers accelerate soundfile numpy qwen-asr
  uv pip install --python "${VENV_PY}" -U silero-vad || echo "note: optional silero-vad skipped (built-in VAD fallback remains active)"
else
  if ! "${PYTHON_BASE}" -m venv "${VENV_DIR}" 2>/dev/null; then
    echo "error: failed to create Python virtualenv with '${PYTHON_BASE} -m venv'." >&2
    echo "On Ubuntu/Debian, install python3-venv first:  sudo apt install -y python3-venv" >&2
    exit 1
  fi
  VENV_PY="${VENV_DIR}/bin/python"
  "${VENV_PY}" -m pip install -U pip wheel
  echo "==> Installing PyTorch & audio stack via pip"
  "${VENV_PY}" -m pip install --index-url "${TORCH_INDEX}" torch torchaudio
  "${VENV_PY}" -m pip install -U transformers accelerate soundfile numpy qwen-asr
  "${VENV_PY}" -m pip install -U silero-vad || echo "note: optional silero-vad skipped (built-in VAD fallback remains active)"
fi

echo "==> Verifying installed Voxt Linux speech runtime"
"${VENV_PY}" - <<'PY'
import torch, transformers, qwen_asr, soundfile
print("SUCCESS! Voxt speech runtime ready:")
print("  torch       :", torch.__version__)
print("  transformers:", transformers.__version__)
print("  CUDA ready  :", torch.cuda.is_available())
if torch.cuda.is_available():
    print("  GPU         :", torch.cuda.get_device_name(0))
PY

echo ""
echo "Done! Voxt will automatically use ${VENV_PY} on next launch."
echo "Run 'voxt' (or click Voxt in Applications) to start using local speech models."
