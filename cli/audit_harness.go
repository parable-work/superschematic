package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/harnessaudit"
)

func newAuditHarnessCmd() *cobra.Command {
	var asJSON bool
	var failOn string

	cmd := &cobra.Command{
		Use:   "harness <path>...",
		Short: "Audit exported agent definitions, run telemetry, and harness issues offline",
		Long: `Analyze exported agent definitions, AgentRun telemetry, self-reported
report_harness_issue entries, and optional tools/mcp-audit.json manifests
completely offline with zero database or network access.

Accepts one or more JSON/JSONL files, directories of JSON/JSONL files, or '-'
to read from standard input. Input shapes are auto-detected:
  - Bundle objects: { definitions?, runs?, harnessIssues?, mcpAudit? }
  - AgentRun / AgentDefinition objects, JSON arrays, or JSONL/NDJSON streams
  - GET <endpoint>/runs/<id>/harness-issues responses ({ runId, issues })
  - tools/mcp-audit.json manifests

Examples:
  superschematic audit harness runs.jsonl definitions.json
  superschematic audit harness ./exports --json
  superschematic audit harness bundle.json --fail-on warn`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAuditHarness(cmd.InOrStdin(), cmd.OutOrStdout(), args, asJSON, failOn)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit the harness audit report as JSON")
	cmd.Flags().StringVar(&failOn, "fail-on", "", `Exit 1 when any finding meets or exceeds severity ("warn" or "error")`)
	return cmd
}

func runAuditHarness(in io.Reader, out io.Writer, paths []string, asJSON bool, failOn string) error {
	failLevel := strings.ToLower(strings.TrimSpace(failOn))
	if failLevel != "" && failLevel != harnessaudit.SeverityWarn && failLevel != harnessaudit.SeverityError {
		return fmt.Errorf("--fail-on %q: expected \"warn\" or \"error\"", failOn)
	}

	input, err := harnessaudit.LoadPaths(paths, in)
	if err != nil {
		return err
	}
	report := harnessaudit.Analyze(input)
	if err := writeAuditHarnessReport(out, report, asJSON); err != nil {
		return err
	}

	switch failLevel {
	case harnessaudit.SeverityError:
		if report.Summary.Errors > 0 {
			return &ExitError{Code: 1, Err: fmt.Errorf("harness audit found %s", countNoun(report.Summary.Errors, "error"))}
		}
	case harnessaudit.SeverityWarn:
		if total := report.Summary.Errors + report.Summary.Warnings; total > 0 {
			return &ExitError{Code: 1, Err: fmt.Errorf("harness audit found %s and %s", countNoun(report.Summary.Errors, "error"), countNoun(report.Summary.Warnings, "warning"))}
		}
	}
	return nil
}

func writeAuditHarnessReport(out io.Writer, report harnessaudit.Report, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}

	s := report.Summary
	if _, err := fmt.Fprintf(out, "Harness audit: %d definition(s), %d run(s), %d harness issue(s), %d visible MCP tool(s) -> %d error(s), %d warning(s), %d info\n",
		s.Definitions, s.Runs, s.HarnessIssues, s.MCPToolsVisible, s.Errors, s.Warnings, s.Info); err != nil {
		return err
	}

	if len(report.Agents) > 0 {
		if _, err := fmt.Fprintln(out, "\nAgents:"); err != nil {
			return err
		}
		for _, a := range report.Agents {
			if _, err := fmt.Fprintf(out, "  - %s: runs=%d failed=%d limitExhausted=%d avgTurns=%.1f maxTokensTruncations=%d silentTurnWarnings=%d harnessIssues=%d\n",
				a.AgentName, a.Runs, a.FailedRuns, a.LimitExhaustedRuns, a.AvgTurns, a.MaxTokensTruncations, a.SilentTurnWarnings, a.HarnessIssues); err != nil {
				return err
			}
		}
	}

	if len(report.HarnessIssues) > 0 {
		if _, err := fmt.Fprintln(out, "\nSelf-reported harness issues:"); err != nil {
			return err
		}
		for _, grp := range report.HarnessIssues {
			target := grp.Category
			if grp.Tool != "" {
				target += "/" + grp.Tool
			}
			if _, err := fmt.Fprintf(out, "  - %s (%d): %s\n", target, grp.Count, grp.SampleSummary); err != nil {
				return err
			}
		}
	}

	if len(report.Findings) == 0 {
		_, err := fmt.Fprintln(out, "\nNo harness findings.")
		return err
	}

	if _, err := fmt.Fprintln(out, "\nFindings:"); err != nil {
		return err
	}
	for _, f := range report.Findings {
		if _, err := fmt.Fprintf(out, "  [%s] %s (%s): %s\n      -> %s\n", strings.ToUpper(f.Severity), f.Scope, f.Code, f.Message, f.Recommendation); err != nil {
			return err
		}
	}
	return nil
}
