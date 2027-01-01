//go:build !aix && !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris

package secretinput

import (
	"errors"
	"os"
)

func isTerminal(*os.File) bool { return false }

func (terminal) Secret(string) ([]byte, error) {
	return nil, errors.New("hidden terminal input is unavailable on this platform")
}
