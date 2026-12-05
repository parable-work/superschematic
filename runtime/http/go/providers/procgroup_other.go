//go:build !unix

package providers

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
)

// ConfigureProcessGroup configures containment on non-Unix platforms (#930).
func ConfigureProcessGroup(_ *exec.Cmd) error {
	return nil
}

// KillProcessGroup terminates the process tree rooted at pid on non-Unix platforms (#930).
func KillProcessGroup(pid int) {
	if pid <= 0 {
		return
	}
	_ = exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/T", "/F").Run()
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}

// ProcessAlive reports whether pid still exists.
func ProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	_ = fmt.Sprint(p.Pid)
	return true
}
