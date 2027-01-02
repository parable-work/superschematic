//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || windows)

package deploylock

import (
	"fmt"
	"os"
	"runtime"
)

func lockDir(string) (*os.File, error) {
	return nil, fmt.Errorf("local deploy locks are unsupported on %s", runtime.GOOS)
}
