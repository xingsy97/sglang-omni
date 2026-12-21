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
exec "${PYTHON_BIN}" "${SERVER_PY}" "\$@"
EOF
  chmod +x "${OUT_DIR}/bin/${name}"
done

echo "Staged Linux CUDA omni runtime in ${OUT_DIR}/bin (${#SERVERS[@]} server entrypoints)"
