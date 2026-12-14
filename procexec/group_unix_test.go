//go:build unix

package procexec_test

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/parable-work/superschematic/procexec"
)

// TestStopGroupStopsTheChildren starts a shell that starts a sleep and
// ignores SIGTERM itself: StopGroup terminates the group, waits, then
// kills it, and the grandchild goes too.
func TestStopGroupStopsTheChildren(t *testing.T) {
	cmd := exec.Command("sh", "-c", "trap '' TERM; sleep 60 & echo $!; wait")
	procexec.SetGroup(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	start := time.Now()
	if err := procexec.StopGroup(cmd.Process.Pid, done, 200*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 200*time.Millisecond {
		t.Errorf("StopGroup returned before the timeout, though the shell ignores SIGTERM")
	}
	deadline := time.Now().Add(5 * time.Second)
	for alive(child) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if alive(child) {
		_ = syscall.Kill(child, syscall.SIGKILL)
		t.Errorf("the group's child %d outlived StopGroup", child)
	}
}

// alive reports whether pid runs: a zombie, killed and not yet reaped
// where no init reaps it, answers signal 0 yet runs nothing.
func alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	i := bytes.LastIndexByte(raw, ')')
	return !(i >= 0 && i+2 < len(raw) && raw[i+2] == 'Z')
}

func TestSignallingNoProcessIsNoError(t *testing.T) {
	if err := procexec.TerminateGroup(0); err != nil {
		t.Error(err)
	}
	if err := procexec.KillGroup(-1); err != nil {
		t.Error(err)
	}
	cmd := exec.Command("true")
	procexec.SetGroup(cmd)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if err := procexec.KillGroup(cmd.Process.Pid); err != nil {
		t.Errorf("KillGroup of a group that is gone = %v", err)
	}
}
