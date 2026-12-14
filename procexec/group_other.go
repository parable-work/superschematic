//go:build !unix

package procexec

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
)

// SetGroup leaves cmd in the caller's group, where no process groups
// exist.
func SetGroup(*exec.Cmd) {}

// TerminateGroup kills the process tree led by pid: without process
// groups there is no signal to ask it to stop.
func TerminateGroup(pid int) error { return KillGroup(pid) }

// KillGroup kills the process tree led by pid (taskkill /T), else, where
// taskkill fails, the process alone. A pid of zero or less is no process.
func KillGroup(pid int) error {
	if pid <= 0 {
		return nil
	}
	if exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/T", "/F").Run() == nil {
		return nil
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return nil
	}
	if err := p.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}
