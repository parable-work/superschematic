//go:build aix || linux || solaris

package secretinput

import "golang.org/x/sys/unix"

const getAttr, setAttr = unix.TCGETS, unix.TCSETS
