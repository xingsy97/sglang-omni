package main

// `Voxt serve` runs Voxt's HTTP API headlessly (without opening a GUI window
// or spawning the desktop helper), sharing the user's Voxt library, dictionary,
// local ASR runtime (omni), and configured language models (Ollama / remote).

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/sgl-project/sglang-omni/Voxt/internal/datadir"
	"github.com/sgl-project/sglang-omni/Voxt/internal/httpapi"
)

const serveUsage = `usage:
  Voxt serve [--listen ADDR] [--token SECRET] [--cors-origin ORIGIN] [--allow-unauth] [--data-dir DIR]

Runs Voxt's HTTP API headlessly without opening a window.
Defaults:
  --listen 127.0.0.1:18765 (or $VOXTNEW_HTTP_LISTEN)
  --token  $VOXTNEW_HTTP_TOKEN (required when binding a non-loopback address such as 0.0.0.0:18765)`

func runServeCLI(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serveCLI(ctx, args, os.Stdout, os.Stderr, nil)
}

func serveCLI(ctx context.Context, args []string, stdout, stderr io.Writer, onReady func(addr string)) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	defListen := strings.TrimSpace(os.Getenv("VOXTNEW_HTTP_LISTEN"))
	if defListen == "" {
		defListen = "127.0.0.1:18765"
	}
	listen := fs.String("listen", defListen, "")
	token := fs.String("token", strings.TrimSpace(os.Getenv("VOXTNEW_HTTP_TOKEN")), "")
	corsOrigin := fs.String("cors-origin", strings.TrimSpace(os.Getenv("VOXTNEW_HTTP_CORS_ORIGIN")), "")
	allowUnauth := fs.Bool("allow-unauth", false, "")
	dataDirFlag := fs.String("data-dir", strings.TrimSpace(os.Getenv("VOXTNEW_DATA_DIR")), "")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		fmt.Fprintln(stderr, serveUsage)
		return exitUsage
	}

	cfg := httpapi.Config{
		ListenAddr:                  strings.TrimSpace(*listen),
		Token:                       strings.TrimSpace(*token),
		CORSOrigin:                  strings.TrimSpace(*corsOrigin),
		AllowUnauthenticatedNetwork: *allowUnauth,
	}
	if err := httpapi.ValidateConfig(cfg); err != nil {
		fmt.Fprintf(stderr, "serve: %v\n", err)
		return exitUsage
	}

	home, dataDir, err := resolveServeDataDir(*dataDirFlag)
	if err != nil {
		fmt.Fprintf(stderr, "serve: %v\n", err)
		return exitInterrupted
	}
	lib, err := openLibrary(dataDir)
	if err != nil {
		fmt.Fprintf(stderr, "serve: open library: %v\n", err)
		return exitInterrupted
	}
	defer lib.close()

	// Single-goroutine event loop so concurrent HTTP handlers can safely read
	// app state via a.post without a GUI window. Asynchronous FIFO enqueue
	// matches mygo's GUI dispatch semantics and prevents re-entrant deadlocks
	// when callbacks invoke a.post (e.g. a.loadDict via synchronous a.async).
	loop := newHeadlessLoop()

	a := newApp(lib, newHelperHost("", ""))
	a.dataHome = home
	a.postQueue = loop.post
	defer func() {
		a.closeHTTPAPI()
		a.closeOmni()
		if a.models != nil {
			a.models.Close()
		}
		loop.stop()
	}()

	addr, err := a.startHTTPAPI(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "serve: %v\n", err)
		return exitInterrupted
	}
	fmt.Fprintf(stdout, "Voxt HTTP API listening on http://%s\n", addr)
	if onReady != nil {
		onReady(addr)
	}
	<-ctx.Done()
	return exitOK
}

type headlessLoop struct {
	mu     sync.Mutex
	cond   *sync.Cond
	queue  []func()
	closed bool
	done   chan struct{}
}

func newHeadlessLoop() *headlessLoop {
	l := &headlessLoop{done: make(chan struct{})}
	l.cond = sync.NewCond(&l.mu)
	go l.run()
	return l
}

func (l *headlessLoop) post(fn func()) {
	if fn == nil {
		return
	}
	l.mu.Lock()
	if !l.closed {
		l.queue = append(l.queue, fn)
		l.cond.Signal()
	}
	l.mu.Unlock()
}

func (l *headlessLoop) run() {
	defer close(l.done)
	for {
		l.mu.Lock()
		for len(l.queue) == 0 && !l.closed {
			l.cond.Wait()
		}
		if len(l.queue) == 0 && l.closed {
			l.mu.Unlock()
			return
		}
		fn := l.queue[0]
		l.queue[0] = nil
		l.queue = l.queue[1:]
		l.mu.Unlock()
		fn()
	}
}

func (l *headlessLoop) stop() {
	l.mu.Lock()
	l.closed = true
	l.cond.Broadcast()
	l.mu.Unlock()
	<-l.done
}

func resolveServeDataDir(explicit string) (home, dataDir string, err error) {
	if explicit != "" {
		abs, err := filepath.Abs(explicit)
		if err != nil {
			return "", "", err
		}
		if err := os.MkdirAll(abs, 0o755); err != nil {
			return "", "", err
		}
		return abs, abs, nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", "", err
	}
	home = filepath.Join(base, "VoxtNew")
	if err := os.MkdirAll(home, 0o755); err != nil {
		return "", "", err
	}
	resolved, _, err := datadir.ResolveWithLibraryKeys(home)
	if err != nil {
		return "", "", err
	}
	return home, resolved, nil
}
