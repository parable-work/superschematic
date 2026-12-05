package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/conformance"
	ir "github.com/parable-work/superschematic/ir"
)

func newConformanceCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "conformance",
		Short: "Replay runtime conformance traces and export formal TLA+ models",
		Long: `conformance verifies NDJSON runtime trace files emitted by Go, TypeScript,
and Rust servers against the formal invariants derived from the compiled
Schema IR (@stateMachine, @fenced, @audience, @accessGrants, @tenantScoped,
@requirePermission, and RFC 9457 error alphabets), and exports TLA+ models
for TLC model checking (#928).`,
		Args: cobra.NoArgs,
	}
	cmd.AddCommand(newConformanceCheckCmd(a))
	cmd.AddCommand(newConformanceExportTLACmd(a))
	return cmd
}

type conformanceCheckFlags struct {
	tracePath      string
	requireActions []string
	allowEmpty     bool
	jsonOutput     bool
	namingPath     string
}

func newConformanceCheckCmd(a *app) *cobra.Command {
	flags := &conformanceCheckFlags{}
	cmd := &cobra.Command{
		Use:   "check <schemas>",
		Short: "Verify an NDJSON runtime trace file against Schema IR invariants",
		Long: `check loads the compiled Schema IR from <schemas> (a services root,
schemas root, or single service directory) and replays the NDJSON trace file
named by --trace through the independent conformance checker (#928).

Every step is checked against Inv_AuthSoundness, Inv_NonInterference,
Inv_AudienceSoundness, Inv_StateMachine, Inv_FenceMonotonic,
Inv_SanitizedErrors, and Inv_NoCoverageBreach. Empty traces fail unless
--allow-empty is set. --require-actions fails the run if any listed action
never appeared in the trace.

Examples:
  superschematic conformance check schemas/services --trace /tmp/trace.ndjson
  superschematic conformance check schemas/services --trace /tmp/trace.ndjson \
    --require-actions AuthCheck,AudienceRead,StateMachineTransition,ErrorEmit
  superschematic conformance check schemas/services --trace /tmp/trace.ndjson --json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runConformanceCheck(cmd, a, flags, args[0])
		},
	}
	cmd.Flags().StringVar(&flags.tracePath, "trace", "", "path to the NDJSON conformance trace file (required)")
	cmd.Flags().StringSliceVar(&flags.requireActions, "require-actions", nil, "comma-separated action types that must appear at least once (e.g. AuthCheck,AudienceRead,ErrorEmit)")
	cmd.Flags().BoolVar(&flags.allowEmpty, "allow-empty", false, "permit an empty trace file without failing Inv_NoCoverageBreach")
	cmd.Flags().BoolVar(&flags.jsonOutput, "json", false, "emit the conformance report as JSON")
	addNamingFlag(cmd, &flags.namingPath, "(default <services-root>/../superschematic.toml)")
	return cmd
}

func runConformanceCheck(cmd *cobra.Command, a *app, flags *conformanceCheckFlags, schemasPath string) error {
	if strings.TrimSpace(flags.tracePath) == "" {
		return errors.New("conformance check: --trace <file> is required")
	}

	reqActions, err := parseRequiredActions(flags.requireActions)
	if err != nil {
		return err
	}

	schemas, err := loadSchemasForConformance(a, schemasPath, flags.namingPath)
	if err != nil {
		return err
	}

	steps, err := conformance.ParseTraceFile(flags.tracePath)
	if err != nil {
		return fmt.Errorf("conformance check: %w", err)
	}

	model := conformance.BuildModel(schemas)
	report := conformance.Check(model, steps, conformance.CheckOptions{
		RequireActions: reqActions,
		AllowEmpty:     flags.allowEmpty,
	})

	if flags.jsonOutput {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprint(cmd.OutOrStdout(), report.FormatHuman()); err != nil {
			return err
		}
	}

	if !report.Passed {
		return &ExitError{
			Code: 1,
			Err:  fmt.Errorf("conformance check failed with %d violation(s)", len(report.Violations)),
		}
	}
	return nil
}

type conformanceExportTLAFlags struct {
	outDir     string
	namingPath string
}

func newConformanceExportTLACmd(a *app) *cobra.Command {
	flags := &conformanceExportTLAFlags{}
	cmd := &cobra.Command{
		Use:   "export-tla <schemas>",
		Short: "Export a TLA+ specification and TLC .cfg from the Schema IR",
		Long: `export-tla reads the compiled Schema IR from <schemas> and writes a
readable .tla specification and matching .cfg file into --out encoding
@stateMachine transitions, @fenced counters, @tenantScoped non-interference,
and @accessGrants revocation (#928).

Examples:
  superschematic conformance export-tla schemas/services --out spec/`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runConformanceExportTLA(cmd, a, flags, args[0])
		},
	}
	cmd.Flags().StringVar(&flags.outDir, "out", "", "directory to write the .tla and .cfg files into (required)")
	addNamingFlag(cmd, &flags.namingPath, "(default <services-root>/../superschematic.toml)")
	return cmd
}

func runConformanceExportTLA(cmd *cobra.Command, a *app, flags *conformanceExportTLAFlags, schemasPath string) error {
	if strings.TrimSpace(flags.outDir) == "" {
		return errors.New("conformance export-tla: --out <dir> is required")
	}

	schemas, err := loadSchemasForConformance(a, schemasPath, flags.namingPath)
	if err != nil {
		return err
	}

	written, err := conformance.ExportTLA(schemas, flags.outDir)
	if err != nil {
		return fmt.Errorf("conformance export-tla: %w", err)
	}
	for _, p := range written {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "wrote %s\n", p); err != nil {
			return err
		}
	}
	return nil
}

func parseRequiredActions(raw []string) ([]string, error) {
	var out []string
	seen := make(map[string]bool)
	for _, item := range raw {
		for _, part := range strings.Split(item, ",") {
			name := strings.TrimSpace(part)
			if name == "" {
				continue
			}
			if !conformance.ValidActionType(name) {
				return nil, fmt.Errorf("conformance check: unknown action %q in --require-actions (valid: %s)", name, strings.Join(conformance.AllActionTypes, ", "))
			}
			if !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	return out, nil
}

func loadSchemasForConformance(a *app, schemasPath, namingPath string) ([]*ir.Schema, error) {
	servicesRoot, singleServiceDir, err := resolveCheckTarget(schemasPath)
	if err != nil {
		return nil, err
	}
	version, err := openVersionAt(a, servicesRoot, namingPath)
	if err != nil {
		return nil, err
	}
	defer version.close()

	var namesToLoad []string
	if singleServiceDir != "" {
		svc, err := version.serviceAt(singleServiceDir)
		if err != nil {
			return nil, err
		}
		// Load the target service and its transitive dependencies so API + DB
		// invariants are checked together.
		visited := map[string]bool{}
		var collect func(name string)
		collect = func(name string) {
			if name == "" || visited[name] {
				return
			}
			visited[name] = true
			namesToLoad = append(namesToLoad, name)
			s, ok := version.service(name)
			if !ok {
				return
			}
			if s.Config.AuthDB != "" {
				collect(s.Config.AuthDB)
			}
			for _, dep := range s.Config.Dependencies {
				collect(dep.Name)
			}
		}
		collect(svc.Name)
	} else {
		for _, svc := range version.services {
			namesToLoad = append(namesToLoad, svc.Name)
		}
	}
	sort.Strings(namesToLoad)

	var schemas []*ir.Schema
	for _, name := range namesToLoad {
		s, _, err := version.load(name)
		if err != nil {
			return nil, fmt.Errorf("loading schema %s: %w", name, err)
		}
		schemas = append(schemas, s)
	}
	return schemas, nil
}
