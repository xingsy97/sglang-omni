#!/usr/bin/env bash
set -euo pipefail

# Stage Voxt's self-contained Linux NVIDIA CUDA speech runtime into <out>/:
#   - <out>/voxt_cuda_server.py   (supervised HTTP/WS speech & VAD server)
#   - <out>/resolve-python.sh     (auto-discovers Voxt venv / conda / venv with torch)
#   - <out>/setup-cuda-env.sh     (one-command isolated CUDA venv installer)
#   - <out>/bin/<server_name>     (relocatable entrypoints expected by internal/omni)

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

mkdir -p "${OUT_DIR}/bin" "${OUT_DIR}/locks"
SERVER_PY="${REPO_ROOT}/sglang_omni/serve/voxt_cuda_server.py"
SETUP_SH="${SCRIPT_DIR}/setup-cuda-env.sh"
LOCKS_DIR="${SCRIPT_DIR}/cuda-locks"

if [[ ! -f "$SERVER_PY" ]]; then
  echo "missing $SERVER_PY" >&2
  exit 1
fi
if [[ ! -f "$SETUP_SH" ]]; then
  echo "missing $SETUP_SH" >&2
  exit 1
fi
if [[ ! -d "$LOCKS_DIR" ]] || ! compgen -G "${LOCKS_DIR}/*.lock" >/dev/null 2>&1; then
  echo "missing SHA-256 lockfiles in $LOCKS_DIR (run Voxt/scripts/generate-cuda-locks.sh)" >&2
  exit 1
fi

cp "$SERVER_PY" "${OUT_DIR}/voxt_cuda_server.py"
chmod 0755 "${OUT_DIR}/voxt_cuda_server.py"

cp "$SETUP_SH" "${OUT_DIR}/setup-cuda-env.sh"
chmod 0755 "${OUT_DIR}/setup-cuda-env.sh"

rm -f "${OUT_DIR}/locks/"*.lock
cp "${LOCKS_DIR}/"*.lock "${OUT_DIR}/locks/"
chmod 0644 "${OUT_DIR}/locks/"*.lock

cat > "${OUT_DIR}/resolve-python.sh" <<EOF
#!/usr/bin/env bash
set -euo pipefail

# Discover the best Python interpreter for voxt_cuda_server.py:
#   1) Explicit \$VOXT_CUDA_PYTHON
#   2) Voxt's managed venv (~/.local/share/voxt/cuda-venv or /opt/voxt/cuda-venv)
#   3) Active \$VIRTUAL_ENV or \$CONDA_PREFIX with torch
#   4) Existing conda / mamba / venv / PATH Python with torch (preferring CUDA)
#   5) Fallback to ${PYTHON_BIN}

if [[ -n "\${VOXT_CUDA_PYTHON:-}" && -x "\${VOXT_CUDA_PYTHON}" ]]; then
  printf '%s\n' "\${VOXT_CUDA_PYTHON}"
  exit 0
fi

# Fast path: mock or sglang-proxy backend needs only stdlib Python.
backend="\${VOXT_CUDA_BACKEND:-}"
if [[ "\${backend}" == "mock" || "\${backend}" == "sglang-proxy" || -n "\${VOXT_CUDA_BACKEND_URL:-}" ]]; then
  command -v "${PYTHON_BIN}" 2>/dev/null || printf '%s\n' "${PYTHON_BIN}"
  exit 0
fi
for arg in "\$@"; do
  if [[ "\${arg}" == "mock" || "\${arg}" == "sglang-proxy" ]]; then
    command -v "${PYTHON_BIN}" 2>/dev/null || printf '%s\n' "${PYTHON_BIN}"
    exit 0
  fi
done

# Quick filesystem check to avoid spawning Python for empty environments.
has_torch_sitepkg() {
  local py="\$1"
  [[ -x "\${py}" ]] || return 1
  local prefix
  prefix="\$(cd "\$(dirname "\${py}")/.." 2>/dev/null && pwd)" || return 1
  compgen -G "\${prefix}/lib/python*/site-packages/torch/__init__.py" >/dev/null 2>&1 || \
  compgen -G "\${prefix}/lib64/python*/site-packages/torch/__init__.py" >/dev/null 2>&1 || \
  compgen -G "/usr/lib/python3/dist-packages/torch/__init__.py" >/dev/null 2>&1
}

probe_python() {
  local py="\$1"
  [[ -x "\${py}" ]] || return 1
  "\${py}" -c 'import torch, sys; sys.exit(0 if torch.cuda.is_available() else 2)' >/dev/null 2>&1
}

candidates=()
add_candidate() {
  local py="\$1"
  [[ -n "\${py}" && -x "\${py}" ]] || return 0
  local existing
  for existing in "\${candidates[@]+\${candidates[@]}}"; do
    [[ "\${existing}" == "\${py}" ]] && return 0
  done
  candidates+=("\${py}")
}

# Priority 1: Voxt's own managed runtime venvs.
add_candidate "\${VOXT_CUDA_VENV:-\${XDG_DATA_HOME:-\$HOME/.local/share}/voxt/cuda-venv}/bin/python"
add_candidate "/opt/voxt/cuda-venv/bin/python"

# Priority 2: Active virtual/conda environments.
[[ -n "\${VIRTUAL_ENV:-}" ]] && add_candidate "\${VIRTUAL_ENV}/bin/python"
[[ -n "\${CONDA_PREFIX:-}" ]] && add_candidate "\${CONDA_PREFIX}/bin/python"

# Priority 3: Common user virtualenvs & conda/mamba installations.
add_candidate "\${HOME}/.venv/bin/python"
add_candidate "\${HOME}/venv/bin/python"

for root in \
  "\${HOME}/miniconda3" \
  "\${HOME}/miniforge3" \
  "\${HOME}/mambaforge" \
  "\${HOME}/anaconda3" \
  "\${HOME}/.conda" \
  "/opt/conda" \
  "/opt/miniconda3" \
  "/opt/miniforge3"; do
  [[ -d "\${root}" ]] || continue
  add_candidate "\${root}/bin/python"
  for env_py in "\${root}"/envs/*/bin/python; do
    [[ -x "\${env_py}" ]] && add_candidate "\${env_py}"
  done
done

# Priority 4: PATH python3 / python.
if p="\$(command -v "${PYTHON_BIN}" 2>/dev/null || true)"; then
  add_candidate "\${p}"
fi
if p="\$(command -v python 2>/dev/null || true)"; then
  add_candidate "\${p}"
fi

cpu_fallback=""
for py in "\${candidates[@]+\${candidates[@]}}"; do
  # Always probe Voxt's managed venv & active envs directly; for others pre-filter by site-packages.
  if [[ "\${py}" == */voxt/cuda-venv/* || "\${py}" == "\${VIRTUAL_ENV:-__none__}/bin/python" || "\${py}" == "\${CONDA_PREFIX:-__none__}/bin/python" ]] || has_torch_sitepkg "\${py}"; then
    rc=0
    probe_python "\${py}" || rc=\$?
    if [[ "\${rc}" -eq 0 ]]; then
      printf '%s\n' "\${py}"
      exit 0
    elif [[ "\${rc}" -eq 2 && -z "\${cpu_fallback}" ]]; then
      cpu_fallback="\${py}"
    fi
  fi
done

if [[ -n "\${cpu_fallback}" ]]; then
  printf '%s\n' "\${cpu_fallback}"
  exit 0
fi

command -v "${PYTHON_BIN}" 2>/dev/null || printf '%s\n' "${PYTHON_BIN}"
EOF
chmod 0755 "${OUT_DIR}/resolve-python.sh"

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
  cat > "${OUT_DIR}/bin/${name}" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
SELF_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PYTHON_BIN="$("${SELF_DIR}/../resolve-python.sh" "$@")"
exec "${PYTHON_BIN}" "${SELF_DIR}/../voxt_cuda_server.py" "$@"
EOF
  chmod 0755 "${OUT_DIR}/bin/${name}"
done

echo "Staged relocatable Linux CUDA omni runtime in ${OUT_DIR} (${#SERVERS[@]} server entrypoints + resolver + setup-cuda-env.sh + $(ls -1 "${OUT_DIR}/locks/"*.lock | wc -l | tr -d ' ') SHA-256 lockfiles)"
