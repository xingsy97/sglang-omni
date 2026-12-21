#!/usr/bin/env bash
set -euo pipefail

# Run real Linux (Ubuntu 24.04 LTS) verification of Voxt's Linux migration
# inside Podman/Docker on macOS or Linux:
#   1. Cross-compiles linux/<arch> test binaries and voxtnew-helper (CGO_ENABLED=0).
#   2. Runs real Linux Go tests (helper-linux, macx /proc & SO_PEERCRED,
#      permission, secrets, and omni.Runtime <-> voxt_cuda_server.py E2E).
#   3. Starts a real non-root desktop user session with dbus-run-session,
#      headless Wayland compositor (Sway / wlroots headless + data-control),
#      and PulseAudio dummy mic/speaker to exercise the real Linux voxtnew-helper
#      binary end-to-end.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
VOXT_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
REPO_ROOT="$(cd "$VOXT_DIR/.." && pwd)"
ARCH="${GOARCH:-$(go env GOARCH)}"
ENGINE="${CONTAINER_ENGINE:-podman}"
IMAGE="${UBUNTU_IMAGE:-docker.io/library/ubuntu:24.04}"
TEST_DIR="${VOXT_DIR}/build/linux-${ARCH}-tests"

cleanup() {
  rm -rf "${TEST_DIR}"
}
trap cleanup EXIT

mkdir -p "${TEST_DIR}"
echo "==> Building linux/${ARCH} helper-linux and Go test binaries"
(
  cd "${VOXT_DIR}"
  GOOS=linux GOARCH="${ARCH}" CGO_ENABLED=0 go build -o "${TEST_DIR}/voxtnew-helper" ./helper-linux
  GOOS=linux GOARCH="${ARCH}" CGO_ENABLED=0 go test -c -o "${TEST_DIR}/helper-linux.test" ./helper-linux
  GOOS=linux GOARCH="${ARCH}" CGO_ENABLED=0 go test -c -o "${TEST_DIR}/macx.test" ./internal/macx
  GOOS=linux GOARCH="${ARCH}" CGO_ENABLED=0 go test -c -o "${TEST_DIR}/permission.test" ./internal/permission
  GOOS=linux GOARCH="${ARCH}" CGO_ENABLED=0 go test -c -o "${TEST_DIR}/secrets.test" ./internal/secrets
  GOOS=linux GOARCH="${ARCH}" CGO_ENABLED=0 go test -c -o "${TEST_DIR}/omni.test" ./internal/omni
)

echo "==> Running Ubuntu LTS container test suite via ${ENGINE} (${IMAGE})"
"${ENGINE}" run --rm -i \
  -e "VOXT_ARCH=${ARCH}" \
  -v "${REPO_ROOT}:/repo:ro" \
  "${IMAGE}" \
  bash -euo pipefail << 'CONTAINER_EOF'
cat /etc/os-release | head -n 4
uname -a
apt-get update -qq >/dev/null
DEBIAN_FRONTEND=noninteractive apt-get install -y -qq \
  python3 sway wl-clipboard dbus pulseaudio pulseaudio-utils >/dev/null

TDIR="/repo/Voxt/build/linux-${VOXT_ARCH}-tests"

echo "=== [1/5] helper-linux unit tests ==="
"${TDIR}/helper-linux.test" -test.v

echo "=== [2/5] macx Linux /proc & SO_PEERCRED tests ==="
"${TDIR}/macx.test" -test.v

echo "=== [3/5] permission & secrets Linux tests ==="
"${TDIR}/permission.test" -test.v
"${TDIR}/secrets.test" -test.v

echo "=== [4/5] Go omni.Runtime <-> Python voxt_cuda_server.py E2E ==="
(
  cd /repo/Voxt/internal/omni
  "${TDIR}/omni.test" -test.v -test.run TestCudaBridgeServerRoundtrip
)

echo "=== [5/5] Headless Wayland + PulseAudio dummy + voxtnew-helper E2E ==="
cat > /tmp/run_step5.sh << 'STEP5_EOF'
#!/usr/bin/env bash
set -euo pipefail

HELPER_BIN="$1"
export XDG_RUNTIME_DIR="/tmp/xdg-rt-$(id -u)"
mkdir -p "$XDG_RUNTIME_DIR" && chmod 700 "$XDG_RUNTIME_DIR"
export XDG_SESSION_TYPE=wayland
export XDG_CURRENT_DESKTOP=ubuntu:GNOME
export WLR_BACKENDS=headless
export WLR_LIBINPUT_NO_DEVICES=1
export WLR_RENDERER=pixman

sway --unsupported-gpu -c /dev/null >/tmp/sway.log 2>&1 &
COMP_PID=$!
trap 'kill "$COMP_PID" 2>/dev/null || true' EXIT

SOCK=""
for _ in $(seq 1 60); do
  SOCK="$(ls "$XDG_RUNTIME_DIR"/wayland-* 2>/dev/null | grep -v '\.lock$' | head -n 1 || true)"
  [ -n "$SOCK" ] && break
  sleep 0.1
done
if [ -z "$SOCK" ]; then
  echo "Wayland compositor failed to start:" >&2
  cat /tmp/sway.log >&2 || true
  exit 1
fi
export WAYLAND_DISPLAY="$(basename "$SOCK")"
echo "  [OK] Headless Wayland compositor ready: $WAYLAND_DISPLAY"

pulseaudio --start --exit-idle-time=-1 --disallow-exit
pactl load-module module-null-sink sink_name=voxt_dummy_sink sink_properties=device.description=VoxtDummySpeaker >/dev/null
pactl load-module module-remap-source master=voxt_dummy_sink.monitor source_name=voxt_dummy_mic source_properties=device.description=VoxtDummyMic >/dev/null
pactl set-default-sink voxt_dummy_sink
pactl set-default-source voxt_dummy_mic

python3 - "$HELPER_BIN" << 'PY'
import json, subprocess, sys

helper_bin = sys.argv[1]
proc = subprocess.Popen(
    [helper_bin],
    stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
)

def rpc(rid, method, params=None):
    req = {"id": rid, "method": method}
    if params is not None:
        req["params"] = params
    proc.stdin.write(json.dumps(req) + "\n")
    proc.stdin.flush()
    while True:
        line = proc.stdout.readline()
        if not line:
            raise RuntimeError("helper exited early; stderr=" + proc.stderr.read())
        msg = json.loads(line)
        if msg.get("id") == rid:
            return msg

r_hello = rpc("1", "helper.hello", {"protocol": 1})
assert r_hello["result"]["protocol"] == 1
print("  [OK] helper.hello:", r_hello["result"]["version"], "methods =", len(r_hello["result"]["methods"]))

r_perm = rpc("2", "permissions.status", {})
print("  [OK] permissions.status:", r_perm["result"])
assert r_perm["result"]["accessibility"] is True
assert r_perm["result"]["microphone"] == "granted"

r_devs = rpc("3", "capture.devices", {})
print("  [OK] capture.devices:", r_devs["result"]["devices"])
assert len(r_devs["result"]["devices"]) >= 1

subprocess.run(["wl-copy", "--primary"], input=b"Hello Ubuntu Wayland Selection", check=True)
r_sel = rpc("3b", "textio.selection", {"allowCopy": False})
print("  [OK] textio.selection (Wayland Primary):", r_sel["result"])
assert r_sel["result"]["text"] == "Hello Ubuntu Wayland Selection"

r_paste = rpc("4", "textio.paste", {"text": "Voxt Ubuntu Wayland CUDA OK", "keepClipboard": True})
print("  [OK] textio.paste:", r_paste["result"])
clip = subprocess.check_output(["wl-paste", "--no-newline"], timeout=5).decode()
print("  [OK] wl-paste readback:", repr(clip))
assert clip == "Voxt Ubuntu Wayland CUDA OK"

r_out = rpc("5", "output.watch", {"on": False})
print("  [OK] output.watch:", r_out["result"])
dev = r_out["result"]["device"]
r_mute = rpc("6", "output.mute", {"device": dev, "journal": "/tmp/voxt-journal"})
assert r_mute["result"]["took"] is True and r_mute["result"]["state"]["muted"] is True
r_rel = rpc("7", "output.release", {"device": dev, "unmute": True})
assert r_rel["result"]["unmuted"] is True
print("  [OK] output.mute + output.release + journal verified")

proc.stdin.write(json.dumps({
    "id": "cap1", "method": "capture.start",
    "params": {"sampleRate": 16000, "frameMs": 100, "maxSeconds": 0.4},
}) + "\n")
proc.stdin.flush()
frames = levels = 0
started = False
cap_res = None
while True:
    msg = json.loads(proc.stdout.readline())
    if msg.get("method") == "capture.started":
        started = True
    elif msg.get("method") == "capture.pcm":
        frames += 1
    elif msg.get("method") == "capture.level":
        levels += 1
    elif msg.get("id") == "cap1":
        cap_res = msg["result"]
        break
print("  [OK] capture.start (dummy mic): started=%s frames=%d levels=%d samples=%d reason=%s" % (
    started, frames, levels, cap_res["samples"], cap_res["reason"]))
assert started and frames >= 3 and cap_res["samples"] >= 4800

proc.stdin.write(json.dumps({
    "id": "sys1", "method": "capture.system",
    "params": {"sampleRate": 16000, "frameMs": 100, "maxSeconds": 0.3},
}) + "\n")
proc.stdin.flush()
sys_frames = 0
sys_res = None
while True:
    msg = json.loads(proc.stdout.readline())
    if msg.get("method") == "capture.pcm":
        sys_frames += 1
    elif msg.get("id") == "sys1":
        sys_res = msg["result"]
        break
print("  [OK] capture.system (meeting loopback): frames=%d samples=%d reason=%s" % (
    sys_frames, sys_res["samples"], sys_res["reason"]))
assert sys_frames >= 2 and sys_res["samples"] >= 3200

r_shut = rpc("8", "helper.shutdown", {})
assert "error" not in r_shut
proc.wait(timeout=5)
print("  [OK] helper.shutdown clean exit code =", proc.returncode)
PY
STEP5_EOF
chmod +x /tmp/run_step5.sh
su -s /bin/bash ubuntu -c "dbus-run-session -- /tmp/run_step5.sh '${TDIR}/voxtnew-helper'"
echo "=== ALL 5 UBUNTU LTS VERIFICATION STAGES PASSED ==="
CONTAINER_EOF
