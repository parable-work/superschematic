package secretinput

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Use an isolated terminal and send signals only to the test subprocess.
// Recording the entire state catches a restore that blindly enables echo.
func TestPromptRestoresTerminal(t *testing.T) {
	const child = "SECRETINPUT_TEST_CHILD"
	if mode := os.Getenv(child); mode != "" {
		p := New(os.Stdin, os.Stdout)
		if p == nil {
			t.Fatal("missing terminal")
		}
		value, err := p.Secret("?")
		if mode == "line" {
			if err != nil || string(value) != "sample" {
				t.Fatalf("line read failed: %v", err)
			}
		} else if !errors.Is(err, context.Canceled) || value != nil {
			t.Fatalf("interrupted prompt returned data or wrong error: %v", err)
		}
		return
	}

	for _, tc := range []struct {
		name string
		sig  os.Signal
	}{
		{"line", nil},
		{"interrupt", os.Interrupt},
		{"terminate", syscall.SIGTERM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
			if err != nil {
				t.Skipf("no pseudo-terminal: %v", err)
			}
			defer master.Close()
			fd := int(master.Fd())
			if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
				t.Fatal(err)
			}
			number, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
			if err != nil {
				t.Fatal(err)
			}
			tty, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|unix.O_NOCTTY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer tty.Close()
			state := func() unix.Termios {
				s, err := unix.IoctlGetTermios(int(tty.Fd()), getAttr)
				if err != nil {
					t.Fatal(err)
				}
				return *s
			}
			original := state()
			if tc.sig == syscall.SIGTERM {
				original.Lflag &^= unix.ECHO
				original.Lflag |= unix.ECHONL
				if err := unix.IoctlSetTermios(int(tty.Fd()), setAttr, &original); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPromptRestoresTerminal$")
			cmd.Env = append(os.Environ(), child+"="+tc.name)
			cmd.Stdin = tty
			var diagnostics bytes.Buffer
			cmd.Stderr = &diagnostics
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			var prompt [1]byte
			if _, err := io.ReadFull(out, prompt[:]); err != nil || prompt[0] != '?' {
				t.Errorf("missing prompt: %v", err)
				cancel()
			} else {
				if state().Lflag&(unix.ECHO|unix.ECHONL) != 0 {
					t.Error("terminal still echoes during prompt")
				}
				if tc.sig != nil {
					err = cmd.Process.Signal(tc.sig)
				} else {
					_, err = master.WriteString("sample\n")
				}
				if err != nil {
					t.Error(err)
					cancel()
				}
			}
			rest, readErr := io.ReadAll(out)
			if err := cmd.Wait(); err != nil || readErr != nil {
				t.Errorf("child: %v, output: %v, %s%s", err, readErr, rest, diagnostics.String())
			}
			if got := state(); got != original {
				t.Errorf("terminal settings changed: got %+v, want %+v", got, original)
			}
		})
	}
}

func TestNoPromptForNonTerminals(t *testing.T) {
	in, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	for _, input := range []io.Reader{in, &bytes.Buffer{}} {
		if IsTerminal(input) || New(input, io.Discard) != nil {
			t.Errorf("accepted %T as a terminal", input)
		}
	}
}
