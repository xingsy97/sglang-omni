#!/usr/bin/env bash
set -euo pipefail

# Package Voxt for Linux (Ubuntu LTS GNOME Wayland + PipeWire + NVIDIA CUDA)
# into:
#   1) Debian/Ubuntu .deb package:  voxt_<version>_<arch>.deb
#   2) Portable standalone tarball: Voxt-<version>-linux-<arch>.tar.gz
#   3) SHA-256 checksums:           SHA256SUMS and per-file .sha256

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
VOXT_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"

ARCH="${GOARCH:-amd64}"
VERSION="${VOXT_VERSION:-}"
SQLITE_LIB="${MYGO_SQLITE_LIBRARY:-}"
OUT_DIR=""
SKIP_BUILD=false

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
    --sqlite-lib)
      SQLITE_LIB="$2"
      shift 2
      ;;
    --out)
      OUT_DIR="$2"
      shift 2
      ;;
    --skip-build)
      SKIP_BUILD=true
      shift
      ;;
    *)
      echo "Usage: $0 [--arch amd64|arm64] [--version X.Y.Z] [--sqlite-lib <path>] [--out <dir>] [--skip-build]" >&2
      exit 2
      ;;
  esac
done

case "${ARCH}" in
  amd64|arm64)
    DEB_ARCH="${ARCH}"
    ;;
  *)
    echo "Unsupported Linux architecture: ${ARCH} (expected amd64 or arm64)" >&2
    exit 1
    ;;
esac

if [[ -z "${VERSION}" ]]; then
  if command -v jq >/dev/null 2>&1; then
    VERSION="$(jq -r '.version' "${VOXT_DIR}/mygo.json")"
  else
    VERSION="$(sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "${VOXT_DIR}/mygo.json" | head -1)"
  fi
fi

# Strip any leading v (e.g. v2.2.0 -> 2.2.0) for Debian policy compliance.
VERSION="${VERSION#v}"
if [[ ! "${VERSION}" =~ ^[0-9][0-9A-Za-z.+~-]*$ ]]; then
  echo "Invalid version '${VERSION}': must start with a digit and match Debian version syntax" >&2
  exit 1
fi

BUILD_DIR="${VOXT_DIR}/build/linux-${ARCH}"
if [[ -z "${OUT_DIR}" ]]; then
  OUT_DIR="${VOXT_DIR}/build/release-linux-${ARCH}"
fi

mkdir -p "${OUT_DIR}"

if [[ "${SKIP_BUILD}" != "true" ]]; then
  build_args=(--arch "${ARCH}" --version "${VERSION}" --out "${BUILD_DIR}")
  if [[ -n "${SQLITE_LIB}" ]]; then
    build_args+=(--sqlite-lib "${SQLITE_LIB}")
  fi
  "${SCRIPT_DIR}/build-linux.sh" "${build_args[@]}"
fi

for req in "${BUILD_DIR}/voxt" "${BUILD_DIR}/voxtnew-helper" "${BUILD_DIR}/libmygo-sqlite3.so" "${BUILD_DIR}/omni/voxt_cuda_server.py" "${BUILD_DIR}/omni/resolve-python.sh" "${BUILD_DIR}/omni/setup-cuda-env.sh" "${BUILD_DIR}/omni/locks/torch-cu128-py312.lock" "${BUILD_DIR}/omni/locks/asr-pypi-py312.lock" "${BUILD_DIR}/omni/bin/qwen3_asr_server"; do
  if [[ ! -f "${req}" ]]; then
    echo "Missing required build artifact: ${req}" >&2
    exit 1
  fi
done

WORK_DIR="$(mktemp -d)"
trap 'rm -rf "${WORK_DIR}"' EXIT

UDEV_RULE_CONTENT='KERNEL=="uinput", GROUP="input", MODE="0660", OPTIONS+="static_node=uinput"'

DESKTOP_ENTRY_CONTENT='[Desktop Entry]
Type=Application
Name=Voxt
GenericName=AI Voice Input
Comment=Local AI voice dictation and HTTP API for Ubuntu Wayland + PipeWire + NVIDIA CUDA
Exec=/usr/bin/voxt
Icon=dev.hehehai.voxtnew
Terminal=false
Categories=AudioVideo;Audio;Utility;
StartupNotify=true
StartupWMClass=Voxt
Keywords=voice;dictation;speech;asr;whisper;qwen;cuda;wayland;
'

# ---------------------------------------------------------------------------
# 1. Portable standalone tarball (Voxt-<version>-linux-<arch>.tar.gz)
# ---------------------------------------------------------------------------
TAR_NAME="Voxt-${VERSION}-linux-${ARCH}"
TAR_STAGE="${WORK_DIR}/${TAR_NAME}"
mkdir -p "${TAR_STAGE}"

cp "${BUILD_DIR}/voxt" "${TAR_STAGE}/voxt"
cp "${BUILD_DIR}/voxtnew-helper" "${TAR_STAGE}/voxtnew-helper"
cp "${BUILD_DIR}/libmygo-sqlite3.so" "${TAR_STAGE}/libmygo-sqlite3.so"
cp -R "${BUILD_DIR}/omni" "${TAR_STAGE}/omni"
chmod 0755 "${TAR_STAGE}/voxt" "${TAR_STAGE}/voxtnew-helper" "${TAR_STAGE}/omni/voxt_cuda_server.py" "${TAR_STAGE}/omni/resolve-python.sh" "${TAR_STAGE}/omni/setup-cuda-env.sh" "${TAR_STAGE}/omni/bin/"*
chmod 0644 "${TAR_STAGE}/libmygo-sqlite3.so" "${TAR_STAGE}/omni/locks/"*.lock
ln -sfn "omni/setup-cuda-env.sh" "${TAR_STAGE}/voxt-setup-cuda"

[[ -f "${VOXT_DIR}/resources/icon.png" ]] && cp "${VOXT_DIR}/resources/icon.png" "${TAR_STAGE}/icon.png"
[[ -f "${VOXT_DIR}/LICENSE" ]] && cp "${VOXT_DIR}/LICENSE" "${TAR_STAGE}/LICENSE"
[[ -f "${VOXT_DIR}/NOTICE" ]] && cp "${VOXT_DIR}/NOTICE" "${TAR_STAGE}/NOTICE"
[[ -f "${VOXT_DIR}/docs/linux-ubuntu-wayland-cuda.md" ]] && cp "${VOXT_DIR}/docs/linux-ubuntu-wayland-cuda.md" "${TAR_STAGE}/README-LINUX.md"
printf '%s\n' "${UDEV_RULE_CONTENT}" > "${TAR_STAGE}/99-voxt-uinput.rules"

cat > "${TAR_STAGE}/install-user.sh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail

# Install Voxt into ~/.local (no root required).
SELF_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
APP_DIR="${HOME}/.local/lib/voxt"
BIN_DIR="${HOME}/.local/bin"
APPS_DIR="${HOME}/.local/share/applications"
ICON_DIR="${HOME}/.local/share/icons/hicolor/512x512/apps"

mkdir -p "${APP_DIR}" "${BIN_DIR}" "${APPS_DIR}" "${ICON_DIR}"
rm -rf "${APP_DIR}/omni"
cp "${SELF_DIR}/voxt" "${SELF_DIR}/voxtnew-helper" "${SELF_DIR}/libmygo-sqlite3.so" "${APP_DIR}/"
cp -R "${SELF_DIR}/omni" "${APP_DIR}/omni"
chmod 0755 "${APP_DIR}/voxt" "${APP_DIR}/voxtnew-helper" "${APP_DIR}/omni/voxt_cuda_server.py" "${APP_DIR}/omni/resolve-python.sh" "${APP_DIR}/omni/setup-cuda-env.sh" "${APP_DIR}/omni/bin/"*
ln -sfn "${APP_DIR}/voxt" "${BIN_DIR}/voxt"
ln -sfn "${APP_DIR}/omni/setup-cuda-env.sh" "${BIN_DIR}/voxt-setup-cuda"

if [[ -f "${SELF_DIR}/icon.png" ]]; then
  cp "${SELF_DIR}/icon.png" "${ICON_DIR}/dev.hehehai.voxtnew.png"
fi

cat > "${APPS_DIR}/dev.hehehai.voxtnew.desktop" <<DESKTOP
[Desktop Entry]
Type=Application
Name=Voxt
GenericName=AI Voice Input
Comment=Local AI voice dictation and HTTP API for Ubuntu Wayland + PipeWire + NVIDIA CUDA
Exec=${BIN_DIR}/voxt
Icon=dev.hehehai.voxtnew
Terminal=false
Categories=AudioVideo;Audio;Utility;
StartupNotify=true
StartupWMClass=Voxt
DESKTOP

command -v update-desktop-database >/dev/null 2>&1 && update-desktop-database "${APPS_DIR}" || true
echo "Installed Voxt into ${APP_DIR} and linked ${BIN_DIR}/voxt"
echo "Make sure ${BIN_DIR} is in your PATH, then run: voxt"
echo "To install Voxt's isolated PyTorch CUDA speech runtime, run: voxt-setup-cuda"
EOF
chmod 0755 "${TAR_STAGE}/install-user.sh"

TAR_FILE="${OUT_DIR}/${TAR_NAME}.tar.gz"
tar -C "${WORK_DIR}" -czf "${TAR_FILE}" "${TAR_NAME}"
echo "==> Created portable archive: ${TAR_FILE}"

# ---------------------------------------------------------------------------
# 2. Debian / Ubuntu .deb package (voxt_<version>_<arch>.deb)
# ---------------------------------------------------------------------------
DEB_FILE="${OUT_DIR}/voxt_${VERSION}_${DEB_ARCH}.deb"
if command -v dpkg-deb >/dev/null 2>&1; then
  DEB_ROOT="${WORK_DIR}/deb-root"
  mkdir -p \
    "${DEB_ROOT}/DEBIAN" \
    "${DEB_ROOT}/usr/lib/voxt" \
    "${DEB_ROOT}/usr/bin" \
    "${DEB_ROOT}/usr/share/applications" \
    "${DEB_ROOT}/usr/share/icons/hicolor/512x512/apps" \
    "${DEB_ROOT}/usr/share/doc/voxt"

  cp "${BUILD_DIR}/voxt" "${DEB_ROOT}/usr/lib/voxt/voxt"
  cp "${BUILD_DIR}/voxtnew-helper" "${DEB_ROOT}/usr/lib/voxt/voxtnew-helper"
  cp "${BUILD_DIR}/libmygo-sqlite3.so" "${DEB_ROOT}/usr/lib/voxt/libmygo-sqlite3.so"
  cp -R "${BUILD_DIR}/omni" "${DEB_ROOT}/usr/lib/voxt/omni"
  chmod 0755 \
    "${DEB_ROOT}/usr/lib/voxt/voxt" \
    "${DEB_ROOT}/usr/lib/voxt/voxtnew-helper" \
    "${DEB_ROOT}/usr/lib/voxt/omni/voxt_cuda_server.py" \
    "${DEB_ROOT}/usr/lib/voxt/omni/resolve-python.sh" \
    "${DEB_ROOT}/usr/lib/voxt/omni/setup-cuda-env.sh" \
    "${DEB_ROOT}/usr/lib/voxt/omni/bin/"*
  chmod 0644 "${DEB_ROOT}/usr/lib/voxt/libmygo-sqlite3.so" "${DEB_ROOT}/usr/lib/voxt/omni/locks/"*.lock

  ln -sfn "../lib/voxt/voxt" "${DEB_ROOT}/usr/bin/voxt"
  ln -sfn "../lib/voxt/omni/setup-cuda-env.sh" "${DEB_ROOT}/usr/bin/voxt-setup-cuda"

  printf '%s' "${DESKTOP_ENTRY_CONTENT}" > "${DEB_ROOT}/usr/share/applications/dev.hehehai.voxtnew.desktop"
  chmod 0644 "${DEB_ROOT}/usr/share/applications/dev.hehehai.voxtnew.desktop"

  if [[ -f "${VOXT_DIR}/resources/icon.png" ]]; then
    cp "${VOXT_DIR}/resources/icon.png" "${DEB_ROOT}/usr/share/icons/hicolor/512x512/apps/dev.hehehai.voxtnew.png"
    chmod 0644 "${DEB_ROOT}/usr/share/icons/hicolor/512x512/apps/dev.hehehai.voxtnew.png"
  fi

  [[ -f "${VOXT_DIR}/LICENSE" ]] && cp "${VOXT_DIR}/LICENSE" "${DEB_ROOT}/usr/share/doc/voxt/LICENSE"
  [[ -f "${VOXT_DIR}/NOTICE" ]] && cp "${VOXT_DIR}/NOTICE" "${DEB_ROOT}/usr/share/doc/voxt/NOTICE"
  [[ -f "${VOXT_DIR}/docs/linux-ubuntu-wayland-cuda.md" ]] && cp "${VOXT_DIR}/docs/linux-ubuntu-wayland-cuda.md" "${DEB_ROOT}/usr/share/doc/voxt/README-LINUX.md"
  printf '%s\n' "${UDEV_RULE_CONTENT}" > "${DEB_ROOT}/usr/share/doc/voxt/99-voxt-uinput.rules"
  chmod 0644 "${DEB_ROOT}/usr/share/doc/voxt/"*

  INSTALLED_KB="$(du -sk "${DEB_ROOT}/usr" | awk '{print $1}')"

  cat > "${DEB_ROOT}/DEBIAN/control" <<EOF
Package: voxt
Version: ${VERSION}
Section: utils
Priority: optional
Architecture: ${DEB_ARCH}
Installed-Size: ${INSTALLED_KB}
Maintainer: Voxt Linux Contributors <voxt@sglang-omni.local>
Homepage: https://github.com/sgl-project/sglang-omni
Depends: libgtk-3-0t64 | libgtk-3-0, libwebkit2gtk-4.1-0, pipewire-pulse | pulseaudio, pulseaudio-utils, wl-clipboard, libsecret-tools, xdg-desktop-portal, python3
Recommends: python3-venv, wtype, grim, fonts-noto-cjk
Suggests: xdg-desktop-portal-gnome
Description: Voxt AI voice input and local HTTP API for Ubuntu Wayland + CUDA
 Voxt provides fast local AI speech-to-text dictation, meeting transcription,
 personal dictionary & snippets, and an opt-in local/LAN HTTP API on Ubuntu LTS
 (GNOME on Wayland + PipeWire + NVIDIA CUDA).
EOF

  cat > "${DEB_ROOT}/DEBIAN/postinst" <<'EOF'
#!/usr/bin/env bash
set -e
if command -v update-desktop-database >/dev/null 2>&1; then
  update-desktop-database -q /usr/share/applications || true
fi
if command -v gtk-update-icon-cache >/dev/null 2>&1; then
  gtk-update-icon-cache -q -t -f /usr/share/icons/hicolor || true
fi
echo "Voxt installed. For local CUDA speech models (Qwen3-ASR / MOSS / Whisper), run once: voxt-setup-cuda"
EOF
chmod 0755 "${DEB_ROOT}/DEBIAN/postinst"

  cat > "${DEB_ROOT}/DEBIAN/postrm" <<'EOF'
#!/usr/bin/env bash
set -e
if command -v update-desktop-database >/dev/null 2>&1; then
  update-desktop-database -q /usr/share/applications || true
fi
if command -v gtk-update-icon-cache >/dev/null 2>&1; then
  gtk-update-icon-cache -q -t -f /usr/share/icons/hicolor || true
fi
EOF
  chmod 0755 "${DEB_ROOT}/DEBIAN/postrm"

  dpkg-deb --root-owner-group --build "${DEB_ROOT}" "${DEB_FILE}"
  echo "==> Created Debian package: ${DEB_FILE}"
else
  echo "note: dpkg-deb not found on this host; skipped .deb packaging (run on Ubuntu/Debian or GitHub Actions to build .deb)"
fi

# ---------------------------------------------------------------------------
# 3. SHA-256 checksums
# ---------------------------------------------------------------------------
(
  cd "${OUT_DIR}"
  rm -f SHA256SUMS ./*.sha256
  files=("$(basename "${TAR_FILE}")")
  if [[ -f "${DEB_FILE}" ]]; then
    files=("$(basename "${DEB_FILE}")" "${files[@]}")
  fi
  for f in "${files[@]}"; do
    if command -v sha256sum >/dev/null 2>&1; then
      sha256sum "${f}" > "${f}.sha256"
    else
      shasum -a 256 "${f}" > "${f}.sha256"
    fi
  done
  cat ./*.sha256 > SHA256SUMS
)

echo "==> Release artifacts in ${OUT_DIR}:"
ls -lh "${OUT_DIR}"
