package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/harnessaudit"
)

func TestAuditHarnessCLI(t *testing.T) {
	tmp := t.TempDir()
	bundlePath := filepath.Join(tmp, "bundle.json")
	bundle := `{
		"definitions": [
			{
				"name": "triage",
				"instructions": "IMPORTANT: YOU MUST classify tickets.",
				"limits": {
					"maxTurns": 6,
					"errorReflectionHint": true
				}
			}
		],
		"runs": [
			{
				"id": "run_1",
				"agentName": "triage",
				"trigger": "route",
				"status": "failed",
				"outcome": "max_turns",
				"turns": 6,
				"transcript": [
					{"kind": "note", "content": "maxTokens reached: discarded 1 partial tool call(s)"},
					{"kind": "note", "content": "silent_turn_warning: outputTokens=0"}
				],
				"input": {
					"_harnessIssues": [
						{"id": "iss_1", "category": "missing_context", "summary": "ticket priority scale undocumented", "turn": 2}
					]
				}
			}
		]
	}`
	if err := os.WriteFile(bundlePath, []byte(bundle), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("human readable output exits 0 by default", func(t *testing.T) {
		var out bytes.Buffer
		cmd := New(Config{})
		cmd.SetOut(&out)
		cmd.SetErr(new(bytes.Buffer))
		cmd.SetArgs([]string{"audit", "harness", bundlePath})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		got := out.String()
		for _, want := range []string{
			"Harness audit: 1 definition(s), 1 run(s), 1 harness issue(s)",
			"legacy_error_reflection_hint",
			"max_tokens_truncation",
			"silent_turn_warnings",
			"missing_context",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("stdout missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("json output and --fail-on warn exits 1", func(t *testing.T) {
		var out bytes.Buffer
		cmd := New(Config{})
		cmd.SetOut(&out)
		cmd.SetErr(new(bytes.Buffer))
		cmd.SetArgs([]string{"audit", "harness", bundlePath, "--json", "--fail-on", "warn"})
		err := cmd.Execute()
		var exitErr *ExitError
		if !errors.As(err, &exitErr) || exitErr.Code != 1 {
			t.Fatalf("expected ExitError(1) with --fail-on warn, got %v", err)
		}
		var rep harnessaudit.Report
		if unmarshalErr := json.Unmarshal(out.Bytes(), &rep); unmarshalErr != nil {
			t.Fatalf("parse json output: %v\n%s", unmarshalErr, out.String())
		}
		if rep.Summary.Definitions != 1 || rep.Summary.Runs != 1 || rep.Summary.HarnessIssues != 1 {
			t.Fatalf("unexpected summary: %+v", rep.Summary)
		}
		if rep.Summary.Warnings == 0 {
			t.Fatalf("expected warnings in report, got %+v", rep.Summary)
		}
	})

	t.Run("stdin input via dash works", func(t *testing.T) {
		var out bytes.Buffer
		cmd := New(Config{})
		cmd.SetIn(strings.NewReader(`{"id":"run_ok","agentName":"clean","turns":2,"status":"done","outcome":"done"}`))
		cmd.SetOut(&out)
		cmd.SetErr(new(bytes.Buffer))
		cmd.SetArgs([]string{"audit", "harness", "-", "--fail-on", "warn"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("expected clean stdin run to exit 0, got %v", err)
		}
		if !strings.Contains(out.String(), "No harness findings.") {
			t.Fatalf("expected clean report, got:\n%s", out.String())
		}
	})

	t.Run("invalid --fail-on value is rejected", func(t *testing.T) {
		cmd := New(Config{})
		cmd.SetOut(new(bytes.Buffer))
		cmd.SetErr(new(bytes.Buffer))
		cmd.SetArgs([]string{"audit", "harness", bundlePath, "--fail-on", "bogus"})
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--fail-on") {
			t.Fatalf("expected --fail-on error, got %v", err)
		}
	})
}
