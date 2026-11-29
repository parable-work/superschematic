package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"
)

// InboundProxy serves HTTP traffic accepted from the tailnet and reverse-proxies
// it to the local application backend (`127.0.0.1:<appPort>`).
type InboundProxy struct {
	server *http.Server
	ln     net.Listener
}

// StartInboundProxy serves reverse-proxied requests on ln to http://<backend>.
func StartInboundProxy(ln net.Listener, backend string, logf func(string, ...any)) (*InboundProxy, error) {
	if logf == nil {
		logf = log.Printf
	}
	target, err := url.Parse("http://" + backend)
	if err != nil {
		return nil, fmt.Errorf("parse inbound backend %q: %w", backend, err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		logf("inbound proxy %s %s -> %s: %v", r.Method, r.URL.Path, backend, err)
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
	}
	srv := &http.Server{
		Handler:           proxy,
		ReadHeaderTimeout: 15 * time.Second,
	}
	p := &InboundProxy{server: srv, ln: ln}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			logf("inbound server stopped: %v", err)
		}
	}()
	return p, nil
}

// Shutdown gracefully stops the inbound proxy.
func (p *InboundProxy) Shutdown(ctx context.Context) error {
	if p == nil || p.server == nil {
		return nil
	}
	return p.server.Shutdown(ctx)
}
