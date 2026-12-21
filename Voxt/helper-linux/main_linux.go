//go:build linux

// Command helper-linux is Voxt's Linux desktop helper (voxtnew-helper) for
// Ubuntu LTS running GNOME on Wayland and PipeWire. It speaks Helper
// protocol 1 over stdin/stdout JSON lines with zero CGO dependencies.
package main

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	server := newHelperServer(os.Stdout)
	defer server.close()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		server.releaseOutputClaims()
		os.Exit(0)
	}()

	if err := server.run(os.Stdin); err != nil {
		fmt.Fprintln(os.Stderr, "voxtnew-helper:", err)
		os.Exit(1)
	}
}
