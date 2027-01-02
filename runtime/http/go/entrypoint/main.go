// Package entrypoint runs the process shell shared by generated Go commands.
package entrypoint

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"go.uber.org/zap"
)

// Main calls run with the process logger and a context canceled by SIGINT
// or SIGTERM. It flushes the log and exits with code 1 on an error.
func Main(stack, kind, name string, run func(context.Context, *zap.Logger) error) {
	logger, err := zap.NewProduction()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: build the logger: %v\n", name, err)
		os.Exit(1)
	}
	logger = logger.With(zap.String("stack", stack), zap.String(kind, name))
	ctx, stop := onSignal()
	started := time.Now()
	err = run(ctx, logger)
	stop()
	switch {
	case kind == "job":
		took := zap.Duration("took", time.Since(started))
		if err != nil {
			logger.Error("job failed", took, zap.Error(err))
		} else {
			logger.Info("job done", took)
		}
	case err != nil:
		message := kind + " failed"
		if kind == "server" || kind == "app" {
			message = kind + " stopped"
		}
		logger.Error(message, zap.Error(err))
	}
	_ = logger.Sync()
	if err != nil {
		os.Exit(1)
	}
}

// Restore the default signal action before notifying any draining worker.
// A second signal must be able to terminate a blocked cleanup.
func onSignal() (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	stop := sync.OnceFunc(func() {
		signal.Stop(signals)
		cancel()
	})
	go func() {
		select {
		case <-signals:
			stop()
		case <-ctx.Done():
		}
	}()
	return ctx, stop
}
