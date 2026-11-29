// Command superschematic-net-tailscale is a zero-privilege userspace Tailscale
// companion binary built on tailscale.com/tsnet.
//
// It runs in two modes:
//   - Sidecar mode (GCP Cloud Run): joins the tailnet, exposes deterministic
//     localhost TCP forwards to external peers, serves /readyz on healthAddr,
//     and runs until SIGTERM/SIGINT.
//   - In-container wrapper mode (Cloudflare Containers): with `--exec -- <cmd...>`,
//     brings up tsnet and all forwards, spawns `<cmd...>`, forwards signals, and
//     deregisters the ephemeral Tailscale node on exit.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"tailscale.com/tsnet"
)

var version = "0.0.0"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(argv []string) int {
	if len(argv) == 1 && argv[0] == "version" {
		fmt.Printf("superschematic-net-tailscale %s\n", version)
		return 0
	}
	fs := flag.NewFlagSet("superschematic-net-tailscale", flag.ContinueOnError)
	configPath := fs.String("config", "", "path to JSON config file (defaults to SUPERSCHEMATIC_NET_CONFIG env var)")
	execMode := fs.Bool("exec", false, "run remaining arguments after -- as the child application process once ready")
	validateOnly := fs.Bool("validate", false, "validate config and exit")
	showVersion := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(argv); err != nil {
		return 2
	}
	if *showVersion {
		fmt.Println(version)
		return 0
	}

	cfg, err := LoadConfig(*configPath, os.Getenv)
	if err != nil {
		log.Printf("superschematic-net-tailscale: %v", err)
		return 2
	}
	if *validateOnly {
		return 0
	}
	execArgs := fs.Args()
	if *execMode && len(execArgs) == 0 {
		log.Printf("superschematic-net-tailscale: --exec requires a command after --")
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	var ready atomic.Bool
	healthSrv, err := startHealthServer(cfg.HealthAddr, &ready)
	if err != nil {
		log.Printf("superschematic-net-tailscale: start health server on %s: %v", cfg.HealthAddr, err)
		return 1
	}
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = healthSrv.Shutdown(shutCtx)
		cancel()
	}()

	authKey, err := ResolveAuthKey(ctx, cfg, os.Getenv, &http.Client{Timeout: 20 * time.Second})
	if err != nil {
		log.Printf("superschematic-net-tailscale: resolve auth key: %v", err)
		return 1
	}

	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		log.Printf("superschematic-net-tailscale: create state dir %s: %v", cfg.StateDir, err)
		return 1
	}

	ts := &tsnet.Server{
		Hostname:  cfg.Hostname,
		AuthKey:   authKey,
		Ephemeral: true,
		Dir:       cfg.StateDir,
		Logf:      func(string, ...any) {},
	}
	defer func() {
		if err := ts.Close(); err != nil {
			log.Printf("superschematic-net-tailscale: close tsnet: %v", err)
		}
	}()

	upCtx, upCancel := context.WithTimeout(ctx, 60*time.Second)
	status, err := ts.Up(upCtx)
	upCancel()
	if err != nil {
		log.Printf("superschematic-net-tailscale: tailnet join failed: %v", err)
		return 1
	}
	log.Printf("superschematic-net-tailscale: connected as %s (%v)", cfg.Hostname, status.TailscaleIPs)

	fwd, err := StartForwarders(ctx, cfg.Forwards, ts.Dial, log.Printf)
	if err != nil {
		log.Printf("superschematic-net-tailscale: %v", err)
		return 1
	}
	defer func() { _ = fwd.Close() }()

	var inbound *InboundProxy
	if cfg.Inbound != nil {
		listenAddr := fmt.Sprintf(":%d", cfg.Inbound.Port)
		var ln net.Listener
		if cfg.Inbound.TLS {
			ln, err = ts.ListenTLS("tcp", listenAddr)
		} else {
			ln, err = ts.Listen("tcp", listenAddr)
		}
		if err != nil {
			log.Printf("superschematic-net-tailscale: inbound listen %s: %v", listenAddr, err)
			return 1
		}
		inbound, err = StartInboundProxy(ln, cfg.Inbound.Backend, log.Printf)
		if err != nil {
			_ = ln.Close()
			log.Printf("superschematic-net-tailscale: start inbound proxy: %v", err)
			return 1
		}
		defer func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = inbound.Shutdown(shutCtx)
			cancel()
		}()
		log.Printf("superschematic-net-tailscale: inbound %s -> %s", listenAddr, cfg.Inbound.Backend)
	}

	ready.Store(true)
	log.Printf("superschematic-net-tailscale: ready on http://%s/readyz", cfg.HealthAddr)

	if *execMode {
		return RunExec(ctx, execArgs, os.Stdin, os.Stdout, os.Stderr)
	}

	<-ctx.Done()
	log.Printf("superschematic-net-tailscale: shutting down")
	return 0
}

func startHealthServer(addr string, ready *atomic.Bool) (*http.Server, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready.Load() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			log.Printf("health server stopped: %v", err)
		}
	}()
	return srv, nil
}
