//go:build unix

package procexec

import (
	"errors"
	"os/exec"
	"syscall"
)

// SetGroup starts cmd in a process group of its own, so TerminateGroup
// and KillGroup reach its children too, and a Ctrl-C at the terminal
// reaches the command that started it first, which stops it in turn.
func SetGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// TerminateGroup sends SIGTERM to the process group led by pid. A group
// that is gone is no error; one that cannot be signalled has its leader
// signalled alone. A pid of zero or less is no process.
func TerminateGroup(pid int) error { return signalGroup(pid, syscall.SIGTERM) }

// KillGroup sends SIGKILL to the process group led by pid, as
// TerminateGroup sends SIGTERM.
func KillGroup(pid int) error { return signalGroup(pid, syscall.SIGKILL) }

func signalGroup(pid int, sig syscall.Signal) error {
	if pid <= 0 {
		return nil
	}
	err := syscall.Kill(-pid, sig)
	if err == nil || errors.Is(err, syscall.ESRCH) {
		return nil
	}
	if err := syscall.Kill(pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}
