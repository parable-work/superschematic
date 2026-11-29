package cli

import (
	"encoding/json"
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/stackdeploy"
)

func init() {
	registerStackCommands(newStackHostCmd)
}

func newStackHostCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "host",
		Short: "Inspect and control managed services deployed onto BYO hosts",
		Args:  cobra.NoArgs,
	}
	cmd.AddCommand(
		newStackHostStatusCmd(a),
		newStackHostLogsCmd(a),
		newStackHostRestartCmd(a),
		newStackHostUninstallCmd(a),
	)
	return cmd
}

func newStackHostStatusCmd(a *app) *cobra.Command {
	var flags stackFlags
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status <environment> [deployable]",
		Short: "Show supervisor, release, and health status for managed BYO host services",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			envName := args[0]
			depName := ""
			if len(args) == 2 {
				depName = args[1]
			}
			params, err := parseParams(flags.params)
			if err != nil {
				return err
			}
			c, err := openDeployContext(cmd, a, &flags, envName, false)
			if err != nil {
				return err
			}
			defer c.close()

			statuses, err := stackdeploy.HostStatus(cmd.Context(), stackdeploy.HostOptions{
				Options:    c.options(cmd, params),
				Deployable: depName,
			})
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(statuses)
			}
			out := cmd.OutOrStdout()
			if len(statuses) == 0 {
				_, _ = fmt.Fprintf(out, "environment %s has no managed host deployables\n", envName)
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "DEPLOYABLE\tHOST\tHOSTNAME\tUNIT\tSTATE\tHEALTH\tRELEASE")
			for _, st := range statuses {
				state := "inactive"
				if st.Active {
					state = "active"
				}
				health := "-"
				if st.Healthy {
					health = "healthy"
				} else if st.Active {
					health = "unhealthy"
				}
				rel := st.Release
				if rel == "" {
					rel = "-"
				}
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					st.Deployable, st.Host, st.Hostname, st.UnitName, state, health, rel)
			}
			_ = tw.Flush()
			return nil
		},
	}
	flags.register(cmd, true)
	cmd.Flags().BoolVar(&asJSON, "json", false, "output status as JSON")
	return cmd
}

func newStackHostLogsCmd(a *app) *cobra.Command {
	var flags stackFlags
	var lines int
	cmd := &cobra.Command{
		Use:   "logs <environment> <deployable>",
		Short: "Fetch recent service logs from a managed BYO host",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			envName, depName := args[0], args[1]
			params, err := parseParams(flags.params)
			if err != nil {
				return err
			}
			c, err := openDeployContext(cmd, a, &flags, envName, false)
			if err != nil {
				return err
			}
			defer c.close()

			return stackdeploy.HostLogs(cmd.Context(), stackdeploy.HostLogsOptions{
				HostOptions: stackdeploy.HostOptions{
					Options:    c.options(cmd, params),
					Deployable: depName,
				},
				Lines:  lines,
				Output: cmd.OutOrStdout(),
			})
		},
	}
	flags.register(cmd, true)
	cmd.Flags().IntVar(&lines, "lines", 100, "maximum number of trailing log lines to fetch")
	return cmd
}

func newStackHostRestartCmd(a *app) *cobra.Command {
	var flags stackFlags
	cmd := &cobra.Command{
		Use:   "restart <environment> <deployable>",
		Short: "Restart a managed service running on a BYO host",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			envName, depName := args[0], args[1]
			params, err := parseParams(flags.params)
			if err != nil {
				return err
			}
			c, err := openDeployContext(cmd, a, &flags, envName, false)
			if err != nil {
				return err
			}
			defer c.close()

			if err := stackdeploy.RestartHost(cmd.Context(), stackdeploy.HostOptions{
				Options:    c.options(cmd, params),
				Deployable: depName,
			}); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "restarted %s in %s\n", depName, envName)
			return nil
		},
	}
	flags.register(cmd, true)
	return cmd
}

func newStackHostUninstallCmd(a *app) *cobra.Command {
	var flags stackFlags
	cmd := &cobra.Command{
		Use:   "uninstall <environment> <deployable>",
		Short: "Stop and remove a managed service from a BYO host",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			envName, depName := args[0], args[1]
			params, err := parseParams(flags.params)
			if err != nil {
				return err
			}
			c, err := openDeployContext(cmd, a, &flags, envName, false)
			if err != nil {
				return err
			}
			defer c.close()

			if err := stackdeploy.UninstallHost(cmd.Context(), stackdeploy.HostOptions{
				Options:    c.options(cmd, params),
				Deployable: depName,
			}); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "uninstalled %s in %s\n", depName, envName)
			return nil
		},
	}
	flags.register(cmd, true)
	return cmd
}
