//go:build unix

package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/procexec"
)

// A command stuck in cleanup still responds to a second Ctrl-C. Send
// both signals only to an isolated copy of this test, never the test runner.
func TestInterruptibleSecondInterrupt(t *testing.T) {
	const child = "SUPERSCHEMATIC_TEST_INTERRUPT_CHILD"
	if os.Getenv(child) == "1" {
		cmd := &cobra.Command{}
		cmd.SetContext(t.Context())
		ctx, stop := interruptible(cmd)
		defer stop()
		fmt.Println("ready")
		<-ctx.Done()
		fmt.Println("stopping")
		time.Sleep(5 * time.Second)
		t.Fatal("command ignored the second interrupt")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInterruptibleSecondInterrupt$")
	cmd.Env = []string{child + "=1", "TMPDIR=" + t.TempDir()}
	procexec.SetGroup(cmd)
	out, err := cmd.StdoutPipe()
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
	scanner := bufio.NewScanner(out)
	for _, want := range []string{"ready", "stopping"} {
		if !scanner.Scan() || scanner.Text() != want {
			t.Fatalf("child said %q, want %q: %v", scanner.Text(), want, scanner.Err())
		}
		if want == "stopping" {
			// The command and the goroutine unregistering the signal
			// handler both wake when the first interrupt cancels ctx.
			time.Sleep(100 * time.Millisecond)
		}
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			t.Fatal(err)
		}
	}
	err = cmd.Wait()
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGINT {
		t.Fatalf("child exit = %v, want SIGINT", err)
	}
}

func TestWorkerdDevCancelledReadinessReapsChild(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// A short-lived stand-in that never starts a server. Cancellation
	// must wait for it before the dev command returns.
	cmd := exec.Command("sleep", "5")
	if _, err := startWorkerdDev(ctx, cmd, "http://127.0.0.1:0"); !errors.Is(err, context.Canceled) {
		t.Fatalf("startup error = %v, want cancellation", err)
	}
	if cmd.ProcessState == nil {
		t.Fatal("workerd was not reaped on a readiness failure")
	}
}

func TestWorkerdDevReportsEarlyExit(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 23")
	_, err := startWorkerdDev(t.Context(), cmd, "http://127.0.0.1:0")
	if err == nil || !strings.Contains(err.Error(), "exited before becoming ready: exit status 23") {
		t.Fatalf("startup error = %v, want the child's exit status", err)
	}
}
