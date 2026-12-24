package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/codeaudit"
	"github.com/parable-work/superschematic/registry"
)

func newAuditCodeCmd(a *app) *cobra.Command {
	var asJSON, strict bool
	var namingPath string
	var clients []string
	cmd := &cobra.Command{
		Use:   "code [<services-root>]",
		Short: "Audit the hand-written code beside the schemas",
		Long: `Audit code loads the schemas and reads the hand-written code beside them:
each TypeScript API's implementation and apps, each site, and the packages
[implementation_paths] typescript_packages names. It reports what a
server's image cannot hold and what a generated surface already does.

  escaped-import            error: an implementation imports a file outside
                            its package, which its server's image leaves out
  raw-sql                   a handler queries a modeled table through its
                            database client, past the repository
  manual-behavior-caller    a handler writes withBehaviorCaller({ ... }) out
                            of its request, in place of behaviorCaller(ctx)
  raw-fetch                 code calls /api/... by hand where the API's
                            TypeScript SDK is generated
  unused-workflow           a table's workflow no @behaviorOperations set
                            serves and no implementation runs
  unused-import-permission  outputs.sql.importPermission, and no create that
                            names a row's own times

Tests and generated files are left out. A finding you mean to keep takes a
comment on its line or the one above, with the reason:

  // superschematic-audit-ignore raw-sql: a vector scan no @query states

The command exits 1 on an error, and with --strict on a warning too. A
schema that does not load is an error: run superschematic check first.

Examples:
  superschematic audit code
  superschematic audit code --strict --json
  superschematic audit code ./schemas/services --client ./web/app/src --client ./scripts`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := ""
			if len(args) == 1 {
				path = args[0]
			}
			return runAuditCode(cmd.OutOrStdout(), a, namingPath, path, clients, asJSON, strict)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "write the result as one JSON document")
	cmd.Flags().BoolVar(&strict, "strict", false, "exit 1 on a warning, as on an error")
	cmd.Flags().StringArrayVar(&clients, "client", nil, "a further directory of code that calls the APIs or imports rows, such as an existing web app or a scripts directory (repeatable)")
	addNamingFlag(cmd, &namingPath, "(default <services-root>/../superschematic.toml)")
	return cmd
}

// auditCodeReport is an audit's result, as --json writes it.
type auditCodeReport struct {
	OK       bool               `json:"ok"`
	Errors   int                `json:"errors"`
	Warnings int                `json:"warnings"`
	Findings []auditCodeFinding `json:"findings"`
}

// auditCodeFinding is one finding: a check's diagnostic and its rule.
type auditCodeFinding struct {
	Rule string `json:"rule"`
	checkDiagnostic
}

func runAuditCode(w io.Writer, a *app, namingPath, path string, clients []string, asJSON, strict bool) error {
	c, err := newChecker(a, namingPath, path)
	if err != nil {
		return err
	}
	if c.target != "" {
		return fmt.Errorf("audit code reads every service of a project, and %s is one service: name the services root", path)
	}
	if checked := c.runSettled(nil); checked.Errors > 0 {
		if !asJSON {
			if err := writeCheckReport(w, checked, false, false); err != nil {
				return err
			}
		}
		return &ExitError{Code: 1, Err: fmt.Errorf("the schemas do not load: fix what superschematic check reports first")}
	}
	project := codeaudit.Project{
		RepoRoot:   filepath.Dir(c.schemasRoot),
		OutputRoot: filepath.Join(c.schemasRoot, "dist"),
		Naming:     c.names,
		Services:   map[string]codeaudit.Service{},
	}
	for _, dir := range clients {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		project.ClientDirs = append(project.ClientDirs, abs)
	}
	for _, service := range c.services {
		outputs, err := registry.ParseOutputs(service.Config.Outputs, c.reg)
		if err != nil {
			return err
		}
		project.Services[service.Name] = codeaudit.Service{Dir: service.Dir, Schema: c.schemas[service.Name], Outputs: outputs}
	}
	findings, err := codeaudit.Run(project)
	if err != nil {
		return err
	}
	report := auditCodeReport{Findings: []auditCodeFinding{}}
	for _, f := range findings {
		severity := "warning"
		if f.Error {
			severity = "error"
			report.Errors++
		} else {
			report.Warnings++
		}
		report.Findings = append(report.Findings, auditCodeFinding{Rule: string(f.Rule), checkDiagnostic: checkDiagnostic{
			Service: f.Service, File: diagnosticPath(f.File), Line: f.Line, Column: f.Column, Severity: severity, Message: f.Message,
		}})
	}
	report.OK = report.Errors == 0 && (!strict || report.Warnings == 0)
	if err := writeAuditCodeReport(w, report, asJSON); err != nil {
		return err
	}
	if !report.OK {
		return &ExitError{Code: 1, Err: fmt.Errorf("audit code found %s and %s", countNoun(report.Errors, "error"), countNoun(report.Warnings, "warning"))}
	}
	return nil
}

func writeAuditCodeReport(w io.Writer, report auditCodeReport, asJSON bool) error {
	if asJSON {
		data, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(w, string(data))
		return err
	}
	for _, f := range report.Findings {
		if _, err := fmt.Fprintf(w, "%s [%s]\n", f.String(), f.Rule); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(w, "Audited the project's code: %s, %s\n", countNoun(report.Errors, "error"), countNoun(report.Warnings, "warning"))
	return err
}
