#!/usr/bin/env bash
set -euo pipefail

# Run real Linux (Ubuntu 24.04 LTS) verification of Voxt's Linux migration
# inside Podman/Docker on macOS or Linux:
#   1. Cross-compiles linux/<arch> helper-linux and Go test binaries (CGO_ENABLED=0).
#   2. Runs real Linux Go tests: helper-linux, macx (/proc, SO_PEERCRED, GNOME proxy),
#      permission, secrets (real GNOME Keyring), i18n, uitext, and omni CUDA bridge
#      (mock + sglang-proxy + WAV + SSE heartbeats + non-mock energy VAD).
#   3. Starts a real non-root Ubuntu desktop session (dbus-run-session, Headless
#      Sway Wayland, PulseAudio dummy mic/sink, GNOME Keyring, and D-Bus
#      org.freedesktop.portal.GlobalShortcuts) to verify voxtnew-helper end-to-end.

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
  GOOS=linux GOARCH="${ARCH}" CGO_ENABLED=0 go test -c -o "${TEST_DIR}/i18n.test" ./internal/i18n
  GOOS=linux GOARCH="${ARCH}" CGO_ENABLED=0 go test -c -o "${TEST_DIR}/uitext.test" ./internal/uitext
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
  python3 python3-dbus python3-gi python3-pil \
  sway grim wl-clipboard dbus libglib2.0-bin \
  gsettings-desktop-schemas dconf-cli dconf-service \
  gnome-keyring libsecret-tools \
  pulseaudio pulseaudio-utils >/dev/null

TDIR="/repo/Voxt/build/linux-${VOXT_ARCH}-tests"

# Install a sample .desktop entry + icon for app.list & app.icons checks.
mkdir -p /usr/local/share/applications /usr/local/share/icons/hicolor/48x48/apps
python3 - << 'PY'
from PIL import Image
Image.new("RGBA", (48, 48), (40, 120, 240, 255)).save("/usr/local/share/icons/hicolor/48x48/apps/voxt-sample.png")
PY
cat > /usr/local/share/applications/voxt-sample.desktop << 'DESK'
[Desktop Entry]
Type=Application
Name=Voxt Sample Terminal
Exec=gnome-terminal
Icon=voxt-sample
Categories=Utility;
DESK

echo "=== [1/6] helper-linux, permission, i18n, and uitext Linux tests ==="
"${TDIR}/helper-linux.test" -test.v
"${TDIR}/permission.test" -test.v
(
  cd /repo/Voxt/internal/i18n
  "${TDIR}/i18n.test" -test.v
)
"${TDIR}/uitext.test" -test.v

echo "=== [2/6] Go omni.Runtime <-> Python voxt_cuda_server.py (mock + sglang-proxy + WAV + SSE + VAD) ==="
(
  cd /repo/Voxt/internal/omni
  "${TDIR}/omni.test" -test.v -test.run "TestCudaBridgeServerRoundtrip|TestCudaBridgeProxyAndEnergyVAD"
)

echo "=== [3-6/6] Ubuntu Desktop Session (GNOME Proxy, Keyring, Portal, Wayland Media, PipeWire/PA) ==="
cat > /tmp/run_desktop_suite.sh << 'STEP_EOF'
#!/usr/bin/env bash
set -euo pipefail

TDIR="$1"
export XDG_RUNTIME_DIR="/tmp/xdg-rt-$(id -u)"
mkdir -p "$XDG_RUNTIME_DIR" && chmod 700 "$XDG_RUNTIME_DIR"
export XDG_SESSION_TYPE=wayland
export XDG_CURRENT_DESKTOP=ubuntu:GNOME
export XDG_DATA_DIRS="/usr/local/share:/usr/share"
export WLR_BACKENDS=headless
export WLR_LIBINPUT_NO_DEVICES=1
export WLR_RENDERER=pixman

sway --unsupported-gpu -c /dev/null >/tmp/sway.log 2>&1 &
COMP_PID=$!
trap 'kill "$COMP_PID" "${PORTAL_PID:-}" "${KEYRING_PID:-}" 2>/dev/null || true' EXIT

SOCK=""
for _ in $(seq 1 60); do
  SOCK="$(ls "$XDG_RUNTIME_DIR"/wayland-* 2>/dev/null | grep -v '\.lock$' | head -n 1 || true)"
  [ -n "$SOCK" ] && break
  sleep 0.1
done
export WAYLAND_DISPLAY="$(basename "$SOCK")"
echo "  [OK] Headless Wayland compositor ready: $WAYLAND_DISPLAY"

pulseaudio --start --exit-idle-time=-1 --disallow-exit
pactl load-module module-null-sink sink_name=voxt_dummy_sink sink_properties=device.description=VoxtDummySpeaker >/dev/null
pactl load-module module-remap-source master=voxt_dummy_sink.monitor source_name=voxt_dummy_mic source_properties=device.description=VoxtDummyMic >/dev/null
pactl set-default-sink voxt_dummy_sink
pactl set-default-source voxt_dummy_mic

echo "=== [3/6] macx Linux /proc, SO_PEERCRED & GNOME gsettings proxy tests ==="
gsettings set org.gnome.system.proxy mode 'manual'
gsettings set org.gnome.system.proxy.http host '10.20.30.40'
gsettings set org.gnome.system.proxy.http port 8088
VOXT_TEST_EXPECT_GNOME_HTTP_PROXY="10.20.30.40:8088" "${TDIR}/macx.test" -test.v
gsettings set org.gnome.system.proxy mode 'none'

echo "=== [4/6] secrets Linux GNOME Keyring (gnome-keyring-daemon + secret-tool) ==="
mkdir -p "$HOME/.local/share/keyrings"
printf 'login' > "$HOME/.local/share/keyrings/default"
cat > "$HOME/.local/share/keyrings/login.keyring" << 'KR'
[keyring]
display-name=login
ctime=0
mtime=0
lock-on-idle=false
lock-after=false
KR
chmod 700 "$HOME/.local/share/keyrings"
chmod 600 "$HOME/.local/share/keyrings/login.keyring"
gnome-keyring-daemon --replace --foreground --components=secrets >/tmp/keyring.log 2>&1 &
KEYRING_PID=$!
sleep 0.4
"${TDIR}/secrets.test" -test.v

echo "=== [5/6] D-Bus org.freedesktop.portal.GlobalShortcuts live signal test ==="
cat > /tmp/mock_portal.py << 'PORTAL_PY'
import dbus, dbus.service, dbus.mainloop.glib
from gi.repository import GLib

dbus.mainloop.glib.DBusGMainLoop(set_as_default=True)
bus = dbus.SessionBus()
bus_name = dbus.service.BusName("org.freedesktop.portal.Desktop", bus)

class Portal(dbus.service.Object):
    def __init__(self):
        super().__init__(bus_name, "/org/freedesktop/portal/desktop")

    @dbus.service.signal("org.freedesktop.portal.GlobalShortcuts", signature="osta{sv}")
    def Activated(self, session_handle, shortcut_id, timestamp, options):
        pass

    @dbus.service.signal("org.freedesktop.portal.GlobalShortcuts", signature="osta{sv}")
    def Deactivated(self, session_handle, shortcut_id, timestamp, options):
        pass

    @dbus.service.method("org.voxt.TestControl", in_signature="s", out_signature="")
    def FireShortcut(self, shortcut_id):
        sess = dbus.ObjectPath("/org/freedesktop/portal/desktop/session/1/voxt")
        self.Activated(sess, shortcut_id, dbus.UInt64(1000), dbus.Dictionary({}, signature="sv"))
        GLib.timeout_add(140, lambda: (self.Deactivated(sess, shortcut_id, dbus.UInt64(1140), dbus.Dictionary({}, signature="sv")), False)[1])

Portal()
print("MOCK_PORTAL_READY", flush=True)
GLib.MainLoop().run()
PORTAL_PY
python3 /tmp/mock_portal.py >/tmp/portal.log 2>&1 &
PORTAL_PID=$!
for _ in $(seq 1 40); do
  grep -q "MOCK_PORTAL_READY" /tmp/portal.log 2>/dev/null && break
  sleep 0.1
done

echo "=== [6/6] Headless Wayland + PulseAudio dummy + voxtnew-helper E2E ==="
python3 - "${TDIR}/voxtnew-helper" << 'PY'
import base64, io, json, os, subprocess, sys, threading, time
from PIL import Image

env = os.environ.copy()
env["VOXT_LINUX_HOTKEY_BACKEND"] = "portal"
proc = subprocess.Popen(
    [sys.argv[1]],
    stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, env=env,
)
events, replies = [], {}
ev_lock = threading.Lock()
reply_cv = threading.Condition()

def reader():
    for line in proc.stdout:
        msg = json.loads(line)
        if msg.get("id"):
            with reply_cv:
                replies[msg["id"]] = msg
                reply_cv.notify_all()
        else:
            with ev_lock:
                events.append(msg)

threading.Thread(target=reader, daemon=True).start()

def rpc(rid, method, params=None, timeout=8.0):
    req = {"id": rid, "method": method}
    if params is not None:
        req["params"] = params
    proc.stdin.write(json.dumps(req) + "\n")
    proc.stdin.flush()
    deadline = time.time() + timeout
    with reply_cv:
        while rid not in replies:
            rem = deadline - time.time()
            if rem <= 0:
                raise TimeoutError(f"timeout waiting for {method}")
            reply_cv.wait(rem)
        return replies.pop(rid)

r_hello = rpc("1", "helper.hello", {"protocol": 1})
assert r_hello["result"]["protocol"] == 1
print("  [OK] helper.hello:", r_hello["result"]["version"], "methods =", len(r_hello["result"]["methods"]))

r_perm = rpc("2", "permissions.status", {})
assert r_perm["result"]["accessibility"] is True and r_perm["result"]["microphone"] == "granted"

r_devs = rpc("3", "capture.devices", {})
assert len(r_devs["result"]["devices"]) >= 1

r_hk = rpc("3a", "hotkey.configure", {
    "bindings": [{"id": "transcribe/0", "behavior": "longPress", "modifiers": {"option": "right"}}],
})
assert r_hk["result"]["installed"] is True
time.sleep(0.25)
subprocess.run([
    "gdbus", "call", "--session",
    "--dest", "org.freedesktop.portal.Desktop",
    "--object-path", "/org/freedesktop/portal/desktop",
    "--method", "org.voxt.TestControl.FireShortcut", "transcribe/0",
], check=True, stdout=subprocess.DEVNULL)
time.sleep(0.4)
with ev_lock:
    portal_ev = [(e["params"]["binding"], e["params"]["phase"]) for e in events if e.get("method") == "hotkey.event"]
assert ("transcribe/0", "down") in portal_ev and ("transcribe/0", "up") in portal_ev
print("  [OK] D-Bus GlobalShortcuts Portal:", portal_ev)

subprocess.run(["wl-copy", "--primary"], input=b"Hello Ubuntu Wayland Selection", check=True)
r_sel = rpc("3b", "textio.selection", {"allowCopy": False})
assert r_sel["result"]["text"] == "Hello Ubuntu Wayland Selection"

r_paste = rpc("4", "textio.paste", {"text": "Voxt Ubuntu Wayland CUDA OK", "keepClipboard": True})
assert subprocess.check_output(["wl-paste", "--no-newline"], timeout=5).decode() == "Voxt Ubuntu Wayland CUDA OK"

r_apps = rpc("4a", "app.list", {"installed": True})
sample = [a for a in r_apps["result"]["apps"] if a.get("bundleId") == "voxt-sample"]
assert len(sample) == 1
r_icons = rpc("4b", "app.icons", {"apps": [{"bundleId": sample[0]["bundleId"], "path": sample[0]["path"]}]})
assert base64.b64decode(r_icons["result"]["icons"][0]["png"])[:4] == b"\x89PNG"

buf = io.BytesIO()
Image.new("RGB", (64, 48), (220, 60, 40)).save(buf, format="PNG")
subprocess.run(["wl-copy", "--type", "image/png"], input=buf.getvalue(), check=True)
r_img = rpc("4c", "clipboard.image", {"maxSide": 128})
assert base64.b64decode(r_img["result"]["jpeg"])[:3] == b"\xff\xd8\xff"

r_scr = rpc("4d", "screen.window", {"maxSide": 800})
assert base64.b64decode(r_scr["result"]["jpeg"])[:3] == b"\xff\xd8\xff"
print("  [OK] Wayland apps/icons, PNG->JPEG clipboard, and grim screenshot verified")

r_out = rpc("5", "output.watch", {"on": False})
dev = r_out["result"]["device"]
assert rpc("6", "output.mute", {"device": dev, "journal": "/tmp/voxt-journal"})["result"]["took"] is True
assert rpc("7", "output.release", {"device": dev, "unmute": True})["result"]["unmuted"] is True

r_cap = rpc("cap1", "capture.start", {"sampleRate": 16000, "frameMs": 100, "maxSeconds": 0.4})
assert r_cap["result"]["samples"] >= 4800
r_sys = rpc("sys1", "capture.system", {"sampleRate": 16000, "frameMs": 100, "maxSeconds": 0.3})
assert r_sys["result"]["samples"] >= 3200
print("  [OK] Mic capture (%d samples) + system loopback (%d samples) verified" % (
    r_cap["result"]["samples"], r_sys["result"]["samples"]))

assert "error" not in rpc("8", "helper.shutdown", {})
proc.wait(timeout=5)
print("  [OK] helper.shutdown clean exit code =", proc.returncode)
PY
STEP_EOF
chmod +x /tmp/run_desktop_suite.sh
su -s /bin/bash ubuntu -c "dbus-run-session -- /tmp/run_desktop_suite.sh '${TDIR}'"
echo "=== ALL 6 UBUNTU LTS VERIFICATION STAGES PASSED ==="
CONTAINER_EOF
