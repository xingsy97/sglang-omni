#!/usr/bin/env bash
set -euo pipefail

# One-command installer for Voxt's isolated Linux CUDA speech runtime.
# Creates ~/.local/share/voxt/cuda-venv (automatically discovered by Voxt's
# omni/bin/* wrappers without needing any environment variables).
#
# Supply-chain security & reliability defaults:
#   - Exact version + SHA-256 hash verification (--require-hashes)
#   - Prebuilt binary wheels only (--only-binary :all:; no setup.py execution)
#   - Transitive resolution disabled at install time (--no-deps)
#   - Strict single-index isolation (PyTorch index ONLY for torch lockfile;
#     PyPI index ONLY for ASR lockfile; ambient EXTRA_INDEX_URL stripped)
#   - Zero-trust mirror support (--torch-mirror / --pypi-mirror keep --require-hashes)
#   - Resilient network defaults (UV_CONCURRENT_DOWNLOADS=2, timeout=300s, retries=10)
#   - Automatic Python 3.12 selection when --python is omitted; non-interactive --clear
#   - Fail-closed if no matching lockfile exists unless --allow-unpinned is set

VENV_DIR="${VOXT_CUDA_VENV:-${XDG_DATA_HOME:-$HOME/.local/share}/voxt/cuda-venv}"
FORCE_CPU=false
CUDA_VARIANT=""
TORCH_MIRROR=""
PYPI_MIRROR="https://pypi.org/simple"
CHECK_ONLY=false
ALLOW_UNPINNED=false
PYTHON_BASE="${VOXT_SETUP_PYTHON:-}"

usage() {
  cat <<'EOF'
Usage: voxt-setup-cuda [options]

Install or inspect Voxt's isolated Linux PyTorch CUDA speech runtime
(supports Qwen3-ASR, MOSS-Transcribe-Diarize, Whisper, and Silero VAD).

By default, installs strictly from bundled SHA-256-pinned lockfiles with:
  --require-hashes --only-binary=:all: --no-deps (single-index isolated)

Options:
  --venv <dir>            Target virtualenv directory (default: ~/.local/share/voxt/cuda-venv)
  --python <bin|ver>      Base Python interpreter or version (default: auto-select 3.12 for lockfile match)
  --cuda-variant <name>   Explicit lockfile variant: cu128 | cu126 | cu124 | cpu
  --torch-mirror <url>    PyTorch wheel index/mirror URL (still strictly verified by SHA-256)
  --pypi-mirror <url>     PyPI simple index/mirror URL (still strictly verified by SHA-256)
  --cuda-index <url>      Alias for --torch-mirror
  --cpu                   Install CPU-only PyTorch instead of NVIDIA CUDA wheels
  --allow-unpinned        Allow falling back to unpinned install if no matching lockfile exists
  --check                 Only check which Python/PyTorch/CUDA environment Voxt will use
  -h, --help              Show this help message

Environment overrides:
  UV_CONCURRENT_DOWNLOADS (default: 2)
  UV_HTTP_TIMEOUT         (default: 300)
  UV_HTTP_RETRIES         (default: 10)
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
    --cuda-variant)
      CUDA_VARIANT="$2"
      shift 2
      ;;
    --torch-mirror|--cuda-index)
      TORCH_MIRROR="$2"
      shift 2
      ;;
    --pypi-mirror)
      PYPI_MIRROR="$2"
      shift 2
      ;;
    --cpu)
      FORCE_CPU=true
      shift
      ;;
    --allow-unpinned)
      ALLOW_UNPINNED=true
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

LOCKS_DIR=""
if [[ -d "${SELF_DIR}/locks" ]]; then
  LOCKS_DIR="${SELF_DIR}/locks"
elif [[ -d "${SELF_DIR}/cuda-locks" ]]; then
  LOCKS_DIR="${SELF_DIR}/cuda-locks"
fi

if [[ "${CHECK_ONLY}" == "true" ]]; then
  RESOLVER="${SELF_DIR}/resolve-python.sh"
  if [[ -x "${RESOLVER}" ]]; then
    PY="$("${RESOLVER}")"
  else
    PY="${VOXT_CUDA_PYTHON:-${VENV_DIR}/bin/python}"
    [[ -x "${PY}" ]] || PY="$(command -v python3)"
  fi
  echo "Selected Python: ${PY}"
  if [[ -n "${LOCKS_DIR}" ]]; then
    echo "Bundled locks  : ${LOCKS_DIR} ($(ls -1 "${LOCKS_DIR}"/*.lock 2>/dev/null | wc -l | tr -d ' ') SHA-256 lockfiles)"
  else
    echo "Bundled locks  : MISSING"
  fi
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

detect_variant() {
  if [[ -n "${CUDA_VARIANT}" ]]; then
    echo "${CUDA_VARIANT}"
    return
  fi
  # If a custom --torch-mirror/--cuda-index ends with /cuXYZ or /cpu, respect it.
  if [[ -n "${TORCH_MIRROR}" ]]; then
    local tail="${TORCH_MIRROR%/}"
    tail="${tail##*/}"
    if [[ "${tail}" =~ ^(cu[0-9]+|cpu)$ ]]; then
      echo "${tail}"
      return
    fi
  fi
  if [[ "${FORCE_CPU}" == "true" ]]; then
    echo "cpu"
    return
  fi
  if ! command -v nvidia-smi >/dev/null 2>&1; then
    echo "==> nvidia-smi not found; selecting CPU PyTorch wheels (pass --cuda-variant to override)" >&2
    echo "cpu"
    return
  fi
  local cuda_ver
  cuda_ver="$(nvidia-smi 2>/dev/null | sed -n 's/.*CUDA Version:[[:space:]]*\([0-9][0-9]*\.[0-9][0-9]*\).*/\1/p' | head -1 || true)"
  echo "==> Detected NVIDIA GPU (driver CUDA Version: ${cuda_ver:-unknown})" >&2
  local major="${cuda_ver%%.*}"
  local minor="${cuda_ver#*.}"
  minor="${minor%%.*}"
  if [[ "${major:-0}" -ge 13 ]] || { [[ "${major:-0}" -eq 12 ]] && [[ "${minor:-0}" -ge 8 ]]; }; then
    echo "cu128"
  elif [[ "${major:-0}" -eq 12 ]] && [[ "${minor:-0}" -ge 6 ]]; then
    echo "cu126"
  else
    echo "cu124"
  fi
}

VARIANT="$(detect_variant)"
if [[ -n "${TORCH_MIRROR}" ]]; then
  TORCH_INDEX="${TORCH_MIRROR}"
else
  TORCH_INDEX="https://download.pytorch.org/whl/${VARIANT}"
fi

# Resilient network defaults (avoid saturating pypi.nvidia.com with 50 parallel giant wheels).
export UV_CONCURRENT_DOWNLOADS="${UV_CONCURRENT_DOWNLOADS:-2}"
export UV_HTTP_TIMEOUT="${UV_HTTP_TIMEOUT:-300}"
export UV_HTTP_RETRIES="${UV_HTTP_RETRIES:-10}"
PIP_TIMEOUT="${VOXT_PIP_TIMEOUT:-300}"
PIP_RETRIES="${VOXT_PIP_RETRIES:-10}"

USE_UV=false
if command -v uv >/dev/null 2>&1; then
  USE_UV=true
fi

# Auto-select a lockfile-supported Python (prefer 3.12, then 3.10) when --python is omitted,
# so hosts whose default `python3` is 3.13+ still hit strict SHA-256 lockfiles cleanly.
if [[ -z "${PYTHON_BASE}" ]]; then
  if [[ "${USE_UV}" == "true" ]]; then
    PYTHON_BASE="3.12"
  elif command -v python3.12 >/dev/null 2>&1; then
    PYTHON_BASE="python3.12"
  elif [[ -x "/usr/bin/python3.12" ]]; then
    PYTHON_BASE="/usr/bin/python3.12"
  elif command -v python3.10 >/dev/null 2>&1; then
    PYTHON_BASE="python3.10"
  elif [[ -x "/usr/bin/python3.10" ]]; then
    PYTHON_BASE="/usr/bin/python3.10"
  else
    PYTHON_BASE="python3"
  fi
fi

echo "==> Target runtime virtualenv: ${VENV_DIR}"
echo "==> Python selector          : ${PYTHON_BASE}"
echo "==> PyTorch wheel variant    : ${VARIANT} (${TORCH_INDEX})"
echo "==> PyPI wheel index         : ${PYPI_MIRROR}"
echo "==> Download policy          : concurrency=${UV_CONCURRENT_DOWNLOADS}, timeout=${UV_HTTP_TIMEOUT}s, retries=${UV_HTTP_RETRIES}"

mkdir -p "$(dirname "${VENV_DIR}")"

if [[ "${USE_UV}" == "true" ]]; then
  echo "==> Creating virtualenv with uv (--clear)"
  uv venv --clear --python "${PYTHON_BASE}" "${VENV_DIR}"
else
  if ! "${PYTHON_BASE}" -m venv --clear "${VENV_DIR}" 2>/dev/null; then
    echo "error: failed to create Python virtualenv with '${PYTHON_BASE} -m venv'." >&2
    echo "On Ubuntu/Debian, install python3-venv first:  sudo apt install -y python3-venv" >&2
    exit 1
  fi
fi

VENV_PY="${VENV_DIR}/bin/python"
PY_TAG="$("${VENV_PY}" -c 'import sys; print(f"py{sys.version_info.major}{sys.version_info.minor}")')"
HOST_ARCH="$(uname -m)"

TORCH_LOCK=""
ASR_LOCK=""
if [[ "${HOST_ARCH}" == "x86_64" && -n "${LOCKS_DIR}" ]]; then
  if [[ -f "${LOCKS_DIR}/torch-${VARIANT}-${PY_TAG}.lock" && -f "${LOCKS_DIR}/asr-pypi-${PY_TAG}.lock" ]]; then
    TORCH_LOCK="${LOCKS_DIR}/torch-${VARIANT}-${PY_TAG}.lock"
    ASR_LOCK="${LOCKS_DIR}/asr-pypi-${PY_TAG}.lock"
  fi
fi

install_locked() {
  local index_url="$1"
  local lock_file="$2"
  echo "==> Installing SHA-256 locked wheels from ${index_url} ($(basename "${lock_file}"))"
  if [[ "${USE_UV}" == "true" ]]; then
    env -u PIP_EXTRA_INDEX_URL -u UV_EXTRA_INDEX_URL \
      uv pip install \
      --python "${VENV_PY}" \
      --index-url "${index_url}" \
      --require-hashes \
      --only-binary :all: \
      --no-deps \
      -r "${lock_file}"
  else
    env -u PIP_EXTRA_INDEX_URL -u UV_EXTRA_INDEX_URL \
      "${VENV_PY}" -m pip install \
      --no-input \
      --disable-pip-version-check \
      --timeout "${PIP_TIMEOUT}" \
      --retries "${PIP_RETRIES}" \
      --index-url "${index_url}" \
      --require-hashes \
      --only-binary :all: \
      --no-deps \
      -r "${lock_file}"
  fi
}

if [[ -n "${TORCH_LOCK}" && -n "${ASR_LOCK}" ]]; then
  echo "==> Supply-chain policy      : STRICT (--require-hashes --only-binary=:all: --no-deps, single-index isolated)"
  install_locked "${TORCH_INDEX}" "${TORCH_LOCK}"
  install_locked "${PYPI_MIRROR}" "${ASR_LOCK}"
else
  if [[ "${ALLOW_UNPINNED}" != "true" ]]; then
    echo "error: no bundled SHA-256 lockfile matches arch=${HOST_ARCH}, python=${PY_TAG}, variant=${VARIANT}." >&2
    echo "Supported SHA-256-locked platforms: Linux x86_64 with Python 3.12 (Ubuntu 24.04) or Python 3.10 (Ubuntu 22.04), variants: cu128, cu126, cu124, cpu." >&2
    echo "Recommended: re-run with '--python 3.12' (or '--python python3.10') to keep strict SHA-256 verification." >&2
    echo "If you intentionally want to bypass lockfile verification, pass '--allow-unpinned'." >&2
    exit 1
  fi
  echo "WARNING: --allow-unpinned specified; installing latest binary wheels without SHA-256 lockfile verification!" >&2
  if [[ "${USE_UV}" == "true" ]]; then
    env -u PIP_EXTRA_INDEX_URL -u UV_EXTRA_INDEX_URL \
      uv pip install --python "${VENV_PY}" --only-binary :all: --index-url "${TORCH_INDEX}" torch torchaudio
    env -u PIP_EXTRA_INDEX_URL -u UV_EXTRA_INDEX_URL \
      uv pip install --python "${VENV_PY}" --only-binary :all: --index-url "${PYPI_MIRROR}" -U transformers accelerate soundfile numpy qwen-asr silero-vad
  else
    env -u PIP_EXTRA_INDEX_URL -u UV_EXTRA_INDEX_URL \
      "${VENV_PY}" -m pip install --timeout "${PIP_TIMEOUT}" --retries "${PIP_RETRIES}" --only-binary :all: --index-url "${TORCH_INDEX}" torch torchaudio
    env -u PIP_EXTRA_INDEX_URL -u UV_EXTRA_INDEX_URL \
      "${VENV_PY}" -m pip install --timeout "${PIP_TIMEOUT}" --retries "${PIP_RETRIES}" --only-binary :all: --index-url "${PYPI_MIRROR}" -U transformers accelerate soundfile numpy qwen-asr silero-vad
  fi
fi

echo "==> Verifying installed Voxt Linux speech runtime"
"${VENV_PY}" - <<'PY'
import torch, torchaudio, transformers, accelerate, qwen_asr, soundfile, silero_vad
print("SUCCESS! Voxt speech runtime ready:")
print("  torch       :", torch.__version__)
print("  torchaudio  :", torchaudio.__version__)
print("  transformers:", transformers.__version__)
print("  CUDA ready  :", torch.cuda.is_available())
if torch.cuda.is_available():
    print("  GPU         :", torch.cuda.get_device_name(0))
PY

echo ""
echo "Done! Voxt will automatically use ${VENV_PY} on next launch."
echo "Run 'voxt' (or click Voxt in Applications) to start using local speech models."
