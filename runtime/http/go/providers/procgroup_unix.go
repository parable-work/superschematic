//go:build unix

package providers

import (
	"os/exec"
	"syscall"
)

// ConfigureProcessGroup places cmd in its own process group (PGID == child PID)
// so KillProcessGroup reaps the entire process tree including grandchildren (#930).
func ConfigureProcessGroup(cmd *exec.Cmd) error {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	return nil
}

// KillProcessGroup sends SIGKILL to the entire process group rooted at pid (#930).
func KillProcessGroup(pid int) {
	if pid <= 0 {
		return
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

// ProcessAlive reports whether pid still exists in the OS process table.
func ProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}
