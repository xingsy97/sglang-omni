//go:build linux

package macx

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
)

func peerPID(c *net.UnixConn) (int, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		cred, sockErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if sockErr != nil {
		return 0, fmt.Errorf("macx: SO_PEERCRED: %w", sockErr)
	}
	if cred == nil {
		return 0, fmt.Errorf("macx: SO_PEERCRED returned empty credentials")
	}
	return int(cred.Pid), nil
}

func procParent(pid int) (int, bool) {
	if pid <= 0 {
		return 0, false
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, false
	}
	// /proc/<pid>/stat wraps comm in parentheses; find the last ')' so
	// spaces or parens in the command name do not shift field indexes.
	s := string(raw)
	closeIdx := strings.LastIndexByte(s, ')')
	if closeIdx < 0 || closeIdx+2 >= len(s) {
		return 0, false
	}
	fields := strings.Fields(s[closeIdx+2:])
	if len(fields) < 2 {
		return 0, false
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, false
	}
	return ppid, true
}

func procPath(pid int) string {
	if pid <= 0 {
		return ""
	}
	p, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(p, " (deleted)")
}
