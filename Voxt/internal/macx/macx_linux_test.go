//go:build linux

package macx

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLinuxPeerCredUnixSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "peer.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}
	defer ln.Close()

	accepted := make(chan *net.UnixConn, 1)
	go func() {
		c, err := ln.AcceptUnix()
		if err == nil {
			accepted <- c
		}
	}()

	cli, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatalf("DialUnix: %v", err)
	}
	defer cli.Close()

	srv := <-accepted
	defer srv.Close()

	pid, err := peerPID(srv)
	if err != nil {
		t.Fatalf("peerPID(SO_PEERCRED): %v", err)
	}
	if pid != os.Getpid() {
		t.Fatalf("peerPID = %d, want %d", pid, os.Getpid())
	}
	exe := procPath(pid)
	if exe == "" || !strings.HasSuffix(exe, ".test") {
		t.Fatalf("procPath(%d) = %q, want test binary path", pid, exe)
	}
	prog := PeerProgram(srv)
	if prog == "" {
		t.Fatalf("PeerProgram returned empty string for live UnixConn")
	}
	t.Logf("SO_PEERCRED pid=%d exe=%s program=%s", pid, exe, prog)
}

func TestLinuxSystemProxiesEnvAndGNOME(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:7890")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:7891")
	t.Setenv("NO_PROXY", "localhost, 127.0.0.1")
	p := SystemProxies()
	if p.HTTP != "127.0.0.1:7890" || p.HTTPS != "127.0.0.1:7891" || len(p.Exceptions) != 2 {
		t.Fatalf("env SystemProxies = %+v", p)
	}

	// Verify fallback to GNOME gsettings when env vars are unset.
	if _, err := exec.LookPath("gsettings"); err != nil {
		t.Skip("gsettings not installed")
	}
	if err := exec.Command("gsettings", "get", "org.gnome.system.proxy", "mode").Run(); err != nil {
		t.Skip("org.gnome.system.proxy schema not installed")
	}
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	gp := SystemProxies()
	t.Logf("GNOME gsettings SystemProxies = %+v", gp)
	if want := os.Getenv("VOXT_TEST_EXPECT_GNOME_HTTP_PROXY"); want != "" && gp.HTTP != want {
		t.Fatalf("GNOME HTTP proxy = %q, want %q", gp.HTTP, want)
	}
}
