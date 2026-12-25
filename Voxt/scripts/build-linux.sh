#!/usr/bin/env bash
set -euo pipefail

# Build Voxt and helper-linux for Ubuntu LTS (GNOME Wayland + PipeWire + CUDA).
# Supports native Linux builds or cross-compiling from macOS with CGO_ENABLED=0.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
VOXT_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
ARCH="${GOARCH:-$(go env GOARCH)}"
VERSION="${VOXT_VERSION:-}"
SQLITE_LIB="${MYGO_SQLITE_LIBRARY:-}"
OUT_DIR=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --arch)
      ARCH="$2"
      shift 2
      ;;
    --version)
      VERSION="$2"
      shift 2
      ;;
    --out)
      OUT_DIR="$2"
      shift 2
      ;;
    --sqlite-lib)
      SQLITE_LIB="$2"
      shift 2
      ;;
    *)
      echo "Usage: $0 [--arch amd64|arm64] [--version X.Y.Z] [--out <dir>] [--sqlite-lib <path>]" >&2
      exit 2
      ;;
  esac
done

if [[ -z "${OUT_DIR}" ]]; then
  OUT_DIR="${VOXT_DIR}/build/linux-${ARCH}"
fi

if [[ -z "${VERSION}" ]]; then
  if command -v jq >/dev/null 2>&1; then
    VERSION="$(jq -r '.version' "${VOXT_DIR}/mygo.json")"
  else
    VERSION="$(sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "${VOXT_DIR}/mygo.json" | head -1)"
  fi
fi

APP_NAME="Voxt"
APP_ID="dev.hehehai.voxtnew"
if command -v jq >/dev/null 2>&1; then
  APP_NAME="$(jq -r '.name // "Voxt"' "${VOXT_DIR}/mygo.json")"
  APP_ID="$(jq -r '.identifier // "dev.hehehai.voxtnew"' "${VOXT_DIR}/mygo.json")"
fi

APP_LDFLAGS="-s -w -X github.com/egoist/mygo.production=1 -X github.com/egoist/mygo.packageName=${APP_NAME} -X github.com/egoist/mygo.packageVersion=${VERSION} -X github.com/egoist/mygo.packageIdentifier=${APP_ID}"

mkdir -p "${OUT_DIR}" "${VOXT_DIR}/resources/linux-${ARCH}/helper"

echo "==> Building helper-linux (linux/${ARCH}, CGO_ENABLED=0, version=${VERSION})"
(
  cd "${VOXT_DIR}"
  GOOS=linux GOARCH="${ARCH}" CGO_ENABLED=0 \
    go build -trimpath -ldflags "-s -w" -o "resources/linux-${ARCH}/helper/voxtnew-helper" ./helper-linux
)
cp "${VOXT_DIR}/resources/linux-${ARCH}/helper/voxtnew-helper" "${OUT_DIR}/voxtnew-helper"

echo "==> Staging relocatable Linux CUDA omni server runtime"
"${SCRIPT_DIR}/build-omni-cuda.sh" --out "${OUT_DIR}/omni"

echo "==> Building Voxt Linux app binary (linux/${ARCH}, CGO_ENABLED=0, version=${VERSION})"
(
  cd "${VOXT_DIR}"
  GOOS=linux GOARCH="${ARCH}" CGO_ENABLED=0 \
    go build -trimpath -ldflags "${APP_LDFLAGS}" -o "${OUT_DIR}/voxt" ./app
)

if [[ -n "${SQLITE_LIB}" ]]; then
  if [[ ! -f "${SQLITE_LIB}" ]]; then
    echo "missing --sqlite-lib: ${SQLITE_LIB}" >&2
    exit 1
  fi
  cp "${SQLITE_LIB}" "${OUT_DIR}/libmygo-sqlite3.so"
  chmod 0644 "${OUT_DIR}/libmygo-sqlite3.so"
else
  echo "==> Fetching SHA-256 verified libmygo-sqlite3.so for linux-${ARCH}"
  PLUGIN_JSON="${VOXT_DIR}/third_party/mygo/plugins/sqlite/mygo-plugin.json"
  if [[ -f "${PLUGIN_JSON}" ]] && command -v jq >/dev/null 2>&1 && command -v curl >/dev/null 2>&1; then
    SQLITE_URL="$(jq -r --arg key "linux-${ARCH}" '.libraries[0].files[$key].url // empty' "${PLUGIN_JSON}")"
    SQLITE_SHA="$(jq -r --arg key "linux-${ARCH}" '.libraries[0].files[$key].sha256 // empty' "${PLUGIN_JSON}")"
    if [[ -n "${SQLITE_URL}" && -n "${SQLITE_SHA}" ]]; then
      CACHE_DIR="${HOME}/.cache/voxt-linux-build/sqlite"
      CACHE_LIB="${CACHE_DIR}/libmygo-sqlite3-${ARCH}-${SQLITE_SHA}.so"
      mkdir -p "${CACHE_DIR}"
      if [[ ! -f "${CACHE_LIB}" ]]; then
        curl -fsSL --retry 3 -o "${CACHE_LIB}.tmp" "${SQLITE_URL}"
        mv "${CACHE_LIB}.tmp" "${CACHE_LIB}"
      fi
      if command -v sha256sum >/dev/null 2>&1; then
        echo "${SQLITE_SHA}  ${CACHE_LIB}" | sha256sum -c -
      else
        echo "${SQLITE_SHA}  ${CACHE_LIB}" | shasum -a 256 -c -
      fi
      cp "${CACHE_LIB}" "${OUT_DIR}/libmygo-sqlite3.so"
      chmod 0644 "${OUT_DIR}/libmygo-sqlite3.so"
    fi
  fi
fi

echo "Built Linux artifacts in ${OUT_DIR}:"
ls -lh "${OUT_DIR}/voxt" "${OUT_DIR}/voxtnew-helper" "${OUT_DIR}/libmygo-sqlite3.so" 2>/dev/null || ls -lh "${OUT_DIR}/voxt" "${OUT_DIR}/voxtnew-helper"
