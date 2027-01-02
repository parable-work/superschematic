//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package deploylock

import (
	"os"

	"golang.org/x/sys/unix"
)

func lockDir(dir string) (*os.File, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX)
		if err != unix.EINTR {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
