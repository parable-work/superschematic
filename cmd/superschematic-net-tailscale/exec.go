package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
)

// RunExec spawns the application command in in-container wrapper mode (e.g.,
// Cloudflare Containers), forwards SIGTERM and SIGINT cleanly to the child,
// waits for it to terminate, and returns the child's exit status. The
// wrapper's context is cancelled by those same signals. Forward only the
// signals, once each, while the child shuts down.
func RunExec(_ context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "superschematic-net-tailscale: --exec requires a command")
		return 2
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Env = os.Environ()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	if err := cmd.Start(); err != nil {
		_, _ = fmt.Fprintf(stderr, "superschematic-net-tailscale: start %q: %v\n", args[0], err)
		return 127
	}

	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	for {
		select {
		case sig := <-sigCh:
			_ = cmd.Process.Signal(sig)
		case waitErr := <-done:
			return exitCode(waitErr)
		}
	}
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
		return exitErr.ExitCode()
	}
	return 1
}
