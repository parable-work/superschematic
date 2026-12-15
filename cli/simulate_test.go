package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSimulateForwardsReportAndStatus(t *testing.T) {
	runner := filepath.Join(t.TempDir(), "runner")
	if err := os.WriteFile(runner, []byte(`#!/bin/sh
printf '%s\n' "$@"
echo diagnostic >&2
exit 2
`), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUPERSCHEMATIC_SIMULATE", runner)
	cmd := New(Config{})
	var out, diag bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&diag)
	cmd.SetArgs([]string{"simulate", "--explain", "my case.json", "--against", "new.json"})
	err := cmd.Execute()
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Code != 2 || out.String() != "my case.json\n--against\nnew.json\n--explain\n" || diag.String() != "diagnostic\n" {
		t.Fatalf("simulate: %v, stdout %q, stderr %q", err, out.String(), diag.String())
	}
}

func TestSimulateMissingRunner(t *testing.T) {
	t.Setenv("SUPERSCHEMATIC_SIMULATE", "")
	t.Setenv("PATH", t.TempDir())
	if _, err := simulatorRunner(); err == nil {
		t.Fatal("missing simulator was accepted")
	}
}
