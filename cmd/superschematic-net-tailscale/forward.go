package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"time"
)

// DialFunc dials a destination over tsnet (or a custom dialer in tests).
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// Forwarder owns a set of localhost TCP listeners that tunnel connections to
// remote peers over tsnet.
type Forwarder struct {
	dial      DialFunc
	logf      func(string, ...any)
	listeners []net.Listener
	wg        sync.WaitGroup
}

// StartForwarders binds every ForwardSpec.Listen address synchronously so the
// caller knows every port is accepting connections before advertising /readyz.
func StartForwarders(ctx context.Context, specs []ForwardSpec, dial DialFunc, logf func(string, ...any)) (*Forwarder, error) {
	if logf == nil {
		logf = log.Printf
	}
	f := &Forwarder{dial: dial, logf: logf}
	for _, spec := range specs {
		ln, err := net.Listen("tcp", spec.Listen)
		if err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("listen %s for %s: %w", spec.Listen, spec.Target, err)
		}
		f.listeners = append(f.listeners, ln)
		f.wg.Add(1)
		go f.serve(ctx, ln, spec.Target)
		f.logf("forwarding %s -> %s", ln.Addr().String(), spec.Target)
	}
	return f, nil
}

// Addrs returns the bound listener addresses, in spec order.
func (f *Forwarder) Addrs() []string {
	out := make([]string, len(f.listeners))
	for i, ln := range f.listeners {
		out[i] = ln.Addr().String()
	}
	return out
}

// Close closes all listeners and waits for active accept loops to exit.
func (f *Forwarder) Close() error {
	var firstErr error
	for _, ln := range f.listeners {
		if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) && firstErr == nil {
			firstErr = err
		}
	}
	f.wg.Wait()
	return firstErr
}

func (f *Forwarder) serve(ctx context.Context, ln net.Listener, target string) {
	defer f.wg.Done()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			f.logf("accept %s: %v", ln.Addr().String(), err)
			continue
		}
		go f.proxyConn(ctx, conn, target)
	}
}

func (f *Forwarder) proxyConn(ctx context.Context, client net.Conn, target string) {
	defer func() { _ = client.Close() }()
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	upstream, err := f.dial(dialCtx, "tcp", target)
	cancel()
	if err != nil {
		f.logf("dial %s: %v", target, err)
		return
	}
	defer func() { _ = upstream.Close() }()

	done := make(chan struct{}, 2)
	copyHalf := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		closeWrite(dst)
		done <- struct{}{}
	}
	go copyHalf(upstream, client)
	go copyHalf(client, upstream)

	<-done
	<-done
}

type writeCloser interface {
	CloseWrite() error
}

func closeWrite(c net.Conn) {
	if wc, ok := c.(writeCloser); ok {
		_ = wc.CloseWrite()
	}
}
