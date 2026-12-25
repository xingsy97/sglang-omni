#!/usr/bin/env bash
set -euo pipefail

# Stage Voxt's Linux NVIDIA CUDA speech runtime wrappers into <out>/bin/.
# Each server binary name expected by Voxt/internal/omni delegates to
# sglang_omni/serve/voxt_cuda_server.py with the chosen Python interpreter.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
OUT_DIR="${REPO_ROOT}/Voxt/build/omni-cuda"
PYTHON_BIN="${VOXT_CUDA_PYTHON:-python3}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --out)
      OUT_DIR="$2"
      shift 2
      ;;
    --python)
      PYTHON_BIN="$2"
      shift 2
      ;;
    *)
      echo "Usage: $0 [--out <dir>] [--python <python3>]" >&2
      exit 2
      ;;
  esac
done

mkdir -p "${OUT_DIR}/bin"
SERVER_PY="${REPO_ROOT}/sglang_omni/serve/voxt_cuda_server.py"
if [[ ! -f "$SERVER_PY" ]]; then
  echo "missing $SERVER_PY" >&2
  exit 1
fi

# Bundle voxt_cuda_server.py alongside bin/ so the staged omni/ directory is
# completely relocatable inside .deb / .tar.gz release packages.
cp "$SERVER_PY" "${OUT_DIR}/voxt_cuda_server.py"
chmod +x "${OUT_DIR}/voxt_cuda_server.py"

SERVERS=(
  qwen3_asr_server
  silero_vad_server
  whisper_server
  parakeet_server
  sensevoice_server
  cohere_transcribe_server
  nemotron_asr_server
  moss_transcribe_diarize_server
)

for name in "${SERVERS[@]}"; do
  cat > "${OUT_DIR}/bin/${name}" <<EOF
#!/usr/bin/env bash
set -euo pipefail
SELF_DIR="\$(cd "\$(dirname "\${BASH_SOURCE[0]}")" && pwd)"
PYTHON_BIN="\${VOXT_CUDA_PYTHON:-${PYTHON_BIN}}"
exec "\${PYTHON_BIN}" "\${SELF_DIR}/../voxt_cuda_server.py" "\$@"
EOF
  chmod +x "${OUT_DIR}/bin/${name}"
done

echo "Staged relocatable Linux CUDA omni runtime in ${OUT_DIR} (${#SERVERS[@]} server entrypoints)"
