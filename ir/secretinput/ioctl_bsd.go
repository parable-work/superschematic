//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package secretinput

import "golang.org/x/sys/unix"

const getAttr, setAttr = unix.TIOCGETA, unix.TIOCSETA
