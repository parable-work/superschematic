package cli_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/cli"
	"github.com/parable-work/superschematic/internal/providertest"
)

func TestProviderTestSandboxBuiltin(t *testing.T) {
	var stdout, stderr bytes.Buffer
	root := cli.New(cli.Config{})
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs([]string{
		"provider", "test", "sandbox",
		"--provider", "builtin",
		"--timeout", "45s",
		"--idle-seconds", "1",
		"--ttl-seconds", "1",
		"--json",
	})
	if err := root.Execute(); err != nil {
		t.Fatalf("provider test sandbox failed: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}
	var report providertest.Report
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode json report: %v\nraw: %s", err, stdout.String())
	}
	if !report.OK() || report.Passed != 7 || report.Failed != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}
}

func TestProviderTestSandboxMissingExecutableFails(t *testing.T) {
	var stdout, stderr bytes.Buffer
	root := cli.New(cli.Config{})
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs([]string{
		"provider", "test", "sandbox",
		"--provider", "/nonexistent/sandbox-provider-binary",
		"--timeout", "5s",
	})
	err := root.Execute()
	if err == nil || !strings.Contains(err.Error(), "start provider") {
		t.Fatalf("expected start provider error, got %v", err)
	}
}
