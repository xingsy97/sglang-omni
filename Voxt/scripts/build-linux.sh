#!/usr/bin/env bash
set -euo pipefail

# Build Voxt and helper-linux for Ubuntu LTS (GNOME Wayland + PipeWire + CUDA).
# Supports native Linux builds or cross-compiling from macOS with CGO_ENABLED=0.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
VOXT_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
ARCH="${GOARCH:-$(go env GOARCH)}"
OUT_DIR="${VOXT_DIR}/build/linux-${ARCH}"

mkdir -p "${OUT_DIR}" "${VOXT_DIR}/resources/linux-${ARCH}/helper"

echo "==> Building helper-linux (linux/${ARCH}, CGO_ENABLED=0)"
(
  cd "${VOXT_DIR}"
  GOOS=linux GOARCH="${ARCH}" CGO_ENABLED=0 \
    go build -o "resources/linux-${ARCH}/helper/voxtnew-helper" ./helper-linux
)
cp "${VOXT_DIR}/resources/linux-${ARCH}/helper/voxtnew-helper" "${OUT_DIR}/voxtnew-helper"

echo "==> Staging Linux CUDA omni server wrappers"
"${SCRIPT_DIR}/build-omni-cuda.sh" --out "${OUT_DIR}/omni"

echo "==> Building Voxt Linux app binary (linux/${ARCH}, CGO_ENABLED=0)"
(
  cd "${VOXT_DIR}"
  GOOS=linux GOARCH="${ARCH}" CGO_ENABLED=0 \
    go build -o "${OUT_DIR}/voxt" ./app
)

echo "Built Linux artifacts in ${OUT_DIR}:"
ls -lh "${OUT_DIR}/voxt" "${OUT_DIR}/voxtnew-helper"
