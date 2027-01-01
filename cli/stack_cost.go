package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/imports"
	"github.com/parable-work/superschematic/internal/stackcost"
	"github.com/parable-work/superschematic/internal/topology"
	ir "github.com/parable-work/superschematic/ir"
)

func init() {
	registerStackCommands(newStackCostCmd)
}

type stackCostFlags struct {
	stackName  string
	envName    string
	ratesPath  string
	jsonOutput bool
	namingPath string
}

func newStackCostCmd(a *app) *cobra.Command {
	flags := &stackCostFlags{}
	cmd := &cobra.Command{
		Use:   "cost [services-root]",
		Short: "Estimate declared hourly, daily, monthly, and yearly infrastructure costs for each stack environment",
		Long: `cost resolves every Stack service and its declared environments (with extends
inheritance) and computes deterministic steady-state infrastructure cost estimates
from the declared compute, database, memory store, and storage specifications.

Pass --rates <file.json> to supply custom SKU unit prices.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			servicesRoot := ""
			if len(args) == 1 {
				servicesRoot = args[0]
			}
			return runStackCost(cmd, a, flags, servicesRoot)
		},
	}
	cmd.Flags().StringVar(&flags.stackName, "stack", "", "filter to one stack name")
	cmd.Flags().StringVar(&flags.envName, "env", "", "filter to one environment name")
	cmd.Flags().StringVar(&flags.ratesPath, "rates", "", "optional JSON rate card file overriding default unit prices")
	cmd.Flags().BoolVar(&flags.jsonOutput, "json", false, "emit machine-readable JSON")
	addNamingFlag(cmd, &flags.namingPath, "(default <services-root>/../superschematic.toml)")
	return cmd
}

func runStackCost(cmd *cobra.Command, a *app, flags *stackCostFlags, servicesRootArg string) error {
	root, err := openServicesRoot(servicesRootArg)
	if err != nil {
		return err
	}
	servicesRoot, schemasRoot := root.dir, root.schemasRoot

	rc := stackcost.DefaultRateCard()
	if flags.ratesPath != "" {
		rc, err = stackcost.LoadRateCard(flags.ratesPath)
		if err != nil {
			return err
		}
	}

	activeNaming, reg, resolvedImports, err := root.openNaming(cmd.Context(), a, flags.namingPath)
	if err != nil {
		return err
	}
	lockFile, err := imports.ReadLockFile(schemasRoot)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	version, err := openSchemaVersion(servicesRoot, activeNaming, reg)
	if err != nil {
		return err
	}
	defer version.close()

	var stacks []*ir.Stack
	for _, svc := range version.services {
		if svc.Config.Kind != ir.SchemaKindStack {
			continue
		}
		schema, _, err := version.load(svc.Name)
		if err != nil {
			return fmt.Errorf("load stack %s: %w", svc.Name, err)
		}
		if st := ir.StackOf(schema); st != nil {
			stacks = append(stacks, st)
		}
	}

	doc, err := topology.Build(topology.Input{
		SchemasRoot:     filepath.Base(schemasRoot),
		Naming:          activeNaming,
		LockFile:        lockFile,
		ResolvedImports: resolvedImports,
		Stacks:          stacks,
	})
	if err != nil {
		return err
	}

	var estimates []stackcost.EnvironmentEstimate
	for _, st := range doc.Stacks {
		if flags.stackName != "" && st.Name != flags.stackName {
			continue
		}
		for _, env := range st.Environments {
			if flags.envName != "" && env.Name != flags.envName {
				continue
			}
			estimates = append(estimates, stackcost.EstimateEnvironment(st.Name, env, rc))
		}
	}

	if flags.jsonOutput {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{
			"currency":     rc.Currency,
			"environments": estimates,
		})
	}

	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "STACK\tENVIRONMENT\tTARGET\tHOURLY\tDAILY\tMONTHLY\tYEARLY"); err != nil {
		return err
	}
	for _, est := range estimates {
		if est.Local {
			if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\tlocal\tlocal\tlocal\tlocal\n", est.Stack, est.Environment, est.Target); err != nil {
				return err
			}
			continue
		}
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t$%.3f\t$%.2f\t$%.2f\t$%.2f\n",
			est.Stack, est.Environment, est.Target,
			est.HourlyUsd, est.DailyUsd, est.MonthlyUsd, est.YearlyUsd); err != nil {
			return err
		}
	}
	return tw.Flush()
}
