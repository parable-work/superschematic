package procexec_test

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/procexec"
)

func shell(t *testing.T, script string) *exec.Cmd {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the tests run sh")
	}
	return exec.Command("sh", "-c", script)
}

func TestOutputKeepsStdoutAndTeesBoth(t *testing.T) {
	cmd := shell(t, "echo out; echo err >&2")
	var seenOut, seenErr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &seenOut, &seenErr
	out, err := procexec.Output(cmd)
	if err != nil || string(out) != "out\n" {
		t.Fatalf("Output = %q, %v, want out", out, err)
	}
	if seenOut.String() != "out\n" || seenErr.String() != "err\n" {
		t.Errorf("the command's writers saw %q and %q, want its output too", seenOut.String(), seenErr.String())
	}
}

func TestOutputFailsWithStderr(t *testing.T) {
	out, err := procexec.Output(shell(t, "echo partial; echo '  it broke  ' >&2; exit 3"))
	var failed *procexec.Error
	if !errors.As(err, &failed) {
		t.Fatalf("Output = %v, want a *procexec.Error", err)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
		t.Errorf("Output's error %v does not unwrap to the exit status", err)
	}
	if failed.Stderr != "it broke" || err.Error() != "exit status 3: it broke" || string(out) != "partial\n" {
		t.Errorf("Output = %q, %q (stderr %q), want the partial output and the trimmed stderr", out, err, failed.Stderr)
	}
	if _, err := procexec.Output(shell(t, "exit 1")); err == nil || err.Error() != "exit status 1" {
		t.Errorf("a failure with no stderr = %v, want the exit status alone", err)
	}
}

func TestOutputViaRunsTheSeam(t *testing.T) {
	cmd := exec.Command("never-run")
	out, err := procexec.OutputVia(cmd, func(c *exec.Cmd) error {
		_, _ = c.Stdout.Write([]byte("faked"))
		_, _ = c.Stderr.Write([]byte("why\n"))
		return errors.New("failed")
	})
	if string(out) != "faked" || err == nil || err.Error() != "failed: why" {
		t.Errorf("OutputVia = %q, %v, want what the seam wrote", out, err)
	}
}

func TestRunProjectNamesTheCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the tests run sh")
	}
	dir := t.TempDir()
	var log bytes.Buffer
	if err := procexec.RunProject(context.Background(), dir, &log, &log, "sh", "-c", "echo $HOME; pwd"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "\n") || strings.Count(log.String(), "\n") != 2 {
		t.Errorf("RunProject wrote %q", log.String())
	}
	err := procexec.RunProject(context.Background(), dir, &log, &log, "sh", "-c", "exit 2")
	if err == nil || !strings.HasPrefix(err.Error(), "sh -c exit 2 in "+dir+": ") {
		t.Errorf("RunProject = %v, want the command and its directory", err)
	}
}
