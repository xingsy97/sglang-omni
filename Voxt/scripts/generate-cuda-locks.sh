#!/usr/bin/env bash
set -euo pipefail

# Reproducibly generate single-index, SHA-256-locked requirements files for
# Voxt's Linux CUDA/CPU speech runtime (x86_64-unknown-linux-gnu, Python 3.12 & 3.10).
#
# Why two single-index lockfiles per install?
#   1) torch-<variant>-py<XY>.lock installs strictly from
#        https://download.pytorch.org/whl/<variant>
#      with NO --extra-index-url (eliminating cross-index dependency confusion).
#   2) asr-pypi-py<XY>.lock installs strictly from
#        https://pypi.org/simple
#      with NO --extra-index-url, excluding torch/torchaudio/triton/nvidia-*/cuda-*
#      already provided by step 1.
# Both steps run with: --require-hashes --only-binary=:all: --no-deps

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
OUT_DIR="${SCRIPT_DIR}/cuda-locks"
mkdir -p "${OUT_DIR}"
rm -f "${OUT_DIR}"/*.lock

if ! command -v uv >/dev/null 2>&1; then
  echo "error: uv is required to regenerate lockfiles" >&2
  exit 1
fi

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

cat > "${TMP_DIR}/torch.in" <<'EOF'
torch
torchaudio
EOF

cat > "${TMP_DIR}/asr.in" <<'EOF'
transformers
accelerate
soundfile
numpy
qwen-asr
silero-vad
EOF

for pyver in 3.12 3.10; do
  pytag="py${pyver/./}"
  for variant in cu128 cu126 cu124 cpu; do
    out="${OUT_DIR}/torch-${variant}-${pytag}.lock"
    torch_index="https://download.pytorch.org/whl/${variant}"
    echo "==> Compiling ${out} (single index: ${torch_index})"
    uv pip compile "${TMP_DIR}/torch.in" \
      --python-platform x86_64-unknown-linux-gnu \
      --python-version "${pyver}" \
      --index-url "${torch_index}" \
      --only-binary :all: \
      --generate-hashes \
      --no-emit-index-url \
      --no-header \
      -o "${out}"
    echo "    packages: $(grep -c '==' "${out}") | $(grep -E '^(torch|torchaudio)==' "${out}" | tr '\n' ' ')"
  done

  echo "==> Compiling ${OUT_DIR}/asr-pypi-${pytag}.lock (single index: https://pypi.org/simple)"
  uv pip compile "${TMP_DIR}/asr.in" \
    --python-platform x86_64-unknown-linux-gnu \
    --python-version "${pyver}" \
    --index-url https://pypi.org/simple \
    --only-binary :all: \
    --generate-hashes \
    --no-emit-index-url \
    --no-header \
    -o "${TMP_DIR}/asr-raw-${pytag}.lock"

  # Strip packages owned by the PyTorch single-index lockfile so Step 2 never
  # overwrites CUDA/CPU PyTorch wheels or torch-pinned sympy/triton/nvidia-*.
  python3 - "${TMP_DIR}/asr-raw-${pytag}.lock" "${OUT_DIR}/asr-pypi-${pytag}.lock" <<'PY'
import re, sys
from pathlib import Path

src, dst = Path(sys.argv[1]), Path(sys.argv[2])
exclude_exact = {
    "torch",
    "torchaudio",
    "torchvision",
    "triton",
    "sympy",
    "mpmath",
    "networkx",
}
exclude_prefixes = ("nvidia-", "cuda-")

lines = src.read_text(encoding="utf-8").splitlines()
out: list[str] = []
skip = False
pkg_re = re.compile(r"^([A-Za-z0-9_.-]+)==[^ ]+")
for line in lines:
    m = pkg_re.match(line)
    if m:
        name = m.group(1).lower().replace("_", "-")
        skip = (name in exclude_exact) or name.startswith(exclude_prefixes)
    if not skip:
        out.append(line)

dst.write_text("\n".join(out).rstrip() + "\n", encoding="utf-8")
PY

  echo "    packages: $(grep -c '==' "${OUT_DIR}/asr-pypi-${pytag}.lock") | $(grep -E '^(transformers|qwen-asr|silero-vad|soundfile|numpy|accelerate)==' "${OUT_DIR}/asr-pypi-${pytag}.lock" | tr '\n' ' ')"
done
