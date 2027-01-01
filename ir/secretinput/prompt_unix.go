//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package secretinput

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

func isTerminal(in *os.File) bool {
	_, err := unix.IoctlGetTermios(int(in.Fd()), getAttr)
	return err == nil
}

func (t terminal) Secret(prompt string) (value []byte, err error) {
	fd := int(t.in.Fd())
	saved, err := unix.IoctlGetTermios(fd, getAttr)
	if err != nil {
		return nil, fmt.Errorf("read terminal settings: %w", err)
	}
	// Subscribe before touching echo and stop only after restoring the
	// original settings. A command may also be listening for cancellation.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	hidden := *saved
	hidden.Lflag &^= unix.ECHO | unix.ECHONL
	hidden.Lflag |= unix.ICANON | unix.ISIG
	if err := unix.IoctlSetTermios(fd, setAttr, &hidden); err != nil {
		return nil, fmt.Errorf("disable terminal echo: %w", err)
	}
	defer func() {
		if restoreErr := unix.IoctlSetTermios(fd, setAttr, saved); restoreErr != nil {
			value, err = nil, fmt.Errorf("restore terminal settings: %w", restoreErr)
		}
		_, _ = io.WriteString(t.out, "\n")
	}()
	if _, err := io.WriteString(t.out, prompt); err != nil {
		return nil, err
	}
	line, err := bufio.NewReader(lineReader{ctx, t.in}).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return bytes.TrimRight(line, "\r\n"), nil
}

// Poll in canonical mode so a signal can end the prompt without waiting
// for Enter or leaving a blocked goroutine reading the next command.
type lineReader struct {
	ctx context.Context
	in  *os.File
}

func (r lineReader) Read(p []byte) (int, error) {
	fds := []unix.PollFd{{Fd: int32(r.in.Fd()), Events: unix.POLLIN}}
	for {
		n, err := unix.Poll(fds, 100)
		if r.ctx.Err() != nil {
			return 0, r.ctx.Err()
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if n > 0 {
			return r.in.Read(p)
		}
	}
}
