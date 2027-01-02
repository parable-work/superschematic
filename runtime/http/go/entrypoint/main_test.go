//go:build unix

package entrypoint

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestSecondSignalTerminatesDrainingProcess(t *testing.T) {
	if os.Getenv("SS_ENTRYPOINT_TEST_CHILD") == "1" {
		Main("test-stack", "worker", "test-worker", func(ctx context.Context, _ *zap.Logger) error {
			fmt.Println("ready")
			<-ctx.Done()
			fmt.Println("draining")
			time.Sleep(time.Minute)
			return nil
		})
		return
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSecondSignalTerminatesDrainingProcess$")
	cmd.Env = append(os.Environ(), "SS_ENTRYPOINT_TEST_CHILD=1")
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	lines := bufio.NewScanner(pipe)
	for _, want := range []string{"ready", "draining"} {
		if !lines.Scan() || lines.Text() != want {
			t.Fatalf("got %q awaiting %q: %v", lines.Text(), want, lines.Err())
		}
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
	}
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGTERM {
		t.Fatalf("second SIGTERM should terminate worker: %v", err)
	}
}
