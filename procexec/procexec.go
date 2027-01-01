// Package procexec runs the commands the core and the extensions run on
// the deploying machine: a command run to completion with its standard
// output kept and its standard error in the error it fails with
// (Output), a build tool run on the project's code with no credential in
// its environment (RunProject, childenv), and a long-running process
// started in a process group of its own, so stopping it stops its
// children too (StartGroup, Process.Stop).
package procexec

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"github.com/parable-work/superschematic/childenv"
)

// Error is a command that failed: how, and what it wrote to standard
// error, trimmed. It says no command line, which may hold a database's
// URL: the caller says what it ran.
type Error struct {
	Err    error
	Stderr string
}

func (e *Error) Error() string {
	if e.Stderr == "" {
		return e.Err.Error()
	}
	return e.Err.Error() + ": " + e.Stderr
}

func (e *Error) Unwrap() error { return e.Err }

// Output runs cmd to completion and returns its standard output. What it
// writes also goes to cmd.Stdout and cmd.Stderr when they are set. A
// command that fails returns what it wrote to standard output and an
// *Error with its standard error.
func Output(cmd *exec.Cmd) ([]byte, error) {
	return OutputVia(cmd, nil)
}

// OutputVia is Output with cmd run by run, a seam a test sets: run writes
// what the command would to cmd.Stdout and cmd.Stderr. Nil is cmd.Run.
func OutputVia(cmd *exec.Cmd, run func(*exec.Cmd) error) ([]byte, error) {
	if run == nil {
		run = (*exec.Cmd).Run
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = tee(&stdout, cmd.Stdout)
	cmd.Stderr = tee(&stderr, cmd.Stderr)
	if err := run(cmd); err != nil {
		return stdout.Bytes(), &Error{Err: err, Stderr: strings.TrimSpace(stderr.String())}
	}
	return stdout.Bytes(), nil
}

func tee(buf *bytes.Buffer, w io.Writer) io.Writer {
	if w == nil {
		return buf
	}
	return io.MultiWriter(buf, w)
}

// RunProject runs name with args in dir as a build of the project's code:
// an install's scripts, a build's plugins, or cargo's build scripts and
// procedural macros. It runs with childenv's environment, no credential
// and a scratch home (D47), its standard output to stdout and its
// standard error to stderr. A failure names the command and dir.
func RunProject(ctx context.Context, dir string, stdout, stderr io.Writer, name string, args ...string) error {
	env, cleanup, err := childenv.Environ()
	if err != nil {
		return err
	}
	defer cleanup()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr, cmd.Env = dir, stdout, stderr, env
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s in %s: %w", name, strings.Join(args, " "), dir, err)
	}
	return nil
}

// Process is a running command and its process group. StartGroup owns Wait.
type Process struct {
	pid  int
	done chan struct{}
	err  error
}

// StartGroup starts cmd in a group of its own. A grandchild that inherits
// an output pipe cannot keep Wait blocked indefinitely after cmd exits.
func StartGroup(cmd *exec.Cmd) (*Process, error) {
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = 2 * time.Second
	}
	SetGroup(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &Process{pid: cmd.Process.Pid, done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

// Done closes once the process has exited and Wait has returned.
func (p *Process) Done() <-chan struct{} { return p.done }

// Err waits for the process and returns its exit error, if any.
func (p *Process) Err() error {
	<-p.done
	return p.err
}

// Stop asks the group to stop, kills it after timeout, and waits for
// the process. Err reports how the process exited.
func (p *Process) Stop(timeout time.Duration) error {
	return StopGroup(p.pid, p.done, timeout)
}

// StopGroup stops the process group led by pid, a process started with
// SetGroup: it asks it to stop (TerminateGroup), waits up to timeout for
// done, the channel closed once the process has exited, then kills the
// group (KillGroup) and waits for done.
func StopGroup(pid int, done <-chan struct{}, timeout time.Duration) error {
	select {
	case <-done:
		return nil
	default:
	}
	if err := TerminateGroup(pid); err != nil {
		return err
	}
	select {
	case <-done:
		return nil
	case <-time.After(timeout):
	}
	if err := KillGroup(pid); err != nil {
		return err
	}
	<-done
	return nil
}
