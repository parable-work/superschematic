package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/sqlmigrate"
)

func TestMigrateAnalyzeSQLFlagSafeAndBlocked(t *testing.T) {
	dir := t.TempDir()
	safeFile := filepath.Join(dir, "001_safe.sql")
	if err := os.WriteFile(safeFile, []byte("CREATE TABLE widgets (id TEXT PRIMARY KEY);\nALTER TABLE widgets ADD COLUMN label TEXT;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	cmd := New(Config{})
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"migrate", "analyze", "--sql", safeFile, "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("expected safe analyze to exit 0, got %v (stderr=%s)", err, stderr.String())
	}

	var safeReport sqlmigrate.SafetyReport
	if err := json.Unmarshal(stdout.Bytes(), &safeReport); err != nil {
		t.Fatalf("unmarshal safe report: %v\nstdout=%s", err, stdout.String())
	}
	if safeReport.Verdict != sqlmigrate.SafetySafe || !safeReport.AdditiveOnly {
		t.Fatalf("expected safe additive report, got %+v", safeReport)
	}

	// Destructive migration must exit with ExitError code 1.
	destructiveFile := filepath.Join(dir, "002_drop.sql")
	if err := os.WriteFile(destructiveFile, []byte("DROP TABLE widgets;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	cmd = New(Config{})
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"migrate", "analyze", "--sql", destructiveFile, "--json"})
	err := cmd.Execute()
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != 1 {
		t.Fatalf("expected ExitError(1) for blocked destructive DDL, got %v", err)
	}

	var blockedReport sqlmigrate.SafetyReport
	if err := json.Unmarshal(stdout.Bytes(), &blockedReport); err != nil {
		t.Fatalf("unmarshal blocked report: %v\nstdout=%s", err, stdout.String())
	}
	if blockedReport.Verdict != sqlmigrate.SafetyBlocked || len(blockedReport.Blocked) != 1 {
		t.Fatalf("expected blocked report with 1 finding, got %+v", blockedReport)
	}

	// Explicitly allowing the finding ID must exit 0 with verdict warn.
	stdout.Reset()
	stderr.Reset()
	cmd = New(Config{})
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"migrate", "analyze", "--sql", destructiveFile, "--allow", blockedReport.Blocked[0], "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("expected allowed destructive analyze to exit 0, got %v", err)
	}
	var allowedReport sqlmigrate.SafetyReport
	if err := json.Unmarshal(stdout.Bytes(), &allowedReport); err != nil {
		t.Fatalf("unmarshal allowed report: %v", err)
	}
	if allowedReport.Verdict != sqlmigrate.SafetyWarn || !allowedReport.HasDestructive {
		t.Fatalf("expected warn + HasDestructive=true, got %+v", allowedReport)
	}

	// Stdin "-" support with markdown output.
	stdout.Reset()
	stderr.Reset()
	cmd = New(Config{})
	cmd.SetIn(strings.NewReader("CREATE INDEX CONCURRENTLY idx_a ON widgets (id);\n"))
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"migrate", "analyze", "--sql", "-"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("expected stdin safe analyze to exit 0, got %v", err)
	}
	if !strings.Contains(stdout.String(), "Migration Safety Analysis: SAFE") {
		t.Fatalf("expected markdown output, got:\n%s", stdout.String())
	}
}
