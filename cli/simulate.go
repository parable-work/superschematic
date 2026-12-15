package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/spf13/cobra"
)

// The simulator links the reference Rust host. Keep it optional for
// compiler-only installations, just like the other standalone runners.
func newSimulateCmd() *cobra.Command {
	var against string
	var explain bool
	cmd := &cobra.Command{
		Use:   "simulate <scenario.json>",
		Short: "Run a Behavior scenario on the in-memory reference host",
		Long:  "Run a Behavior scenario on the in-memory reference host. Print a JSON report and exit 1 for unmet expectations or differences. Build the runner with make simulator.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			runner, err := simulatorRunner()
			if err != nil {
				return err
			}
			argv := []string{args[0]}
			if cmd.Flags().Changed("against") {
				if against == "" {
					return errors.New("simulate: --against needs a variant file")
				}
				argv = append(argv, "--against", against)
			}
			if explain {
				argv = append(argv, "--explain")
			}
			run := exec.CommandContext(cmd.Context(), runner, argv...)
			run.Stdout, run.Stderr = cmd.OutOrStdout(), cmd.ErrOrStderr()
			if err := run.Run(); err != nil {
				var exit *exec.ExitError
				if errors.As(err, &exit) && exit.ExitCode() > 0 {
					return &ExitError{Code: exit.ExitCode(), Err: err}
				}
				return fmt.Errorf("simulate: run %s: %w", runner, err)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&against, "against", "", "compare the same steps against another set of types and declarations")
	cmd.Flags().BoolVar(&explain, "explain", false, "include rule and execution details for each step")
	return cmd
}

func simulatorRunner() (string, error) {
	const binary = "superschematic-simulate"
	if path := os.Getenv("SUPERSCHEMATIC_SIMULATE"); path != "" {
		return path, nil
	}
	if self, err := os.Executable(); err == nil {
		if path, err := exec.LookPath(filepath.Join(filepath.Dir(self), binary)); err == nil {
			return path, nil
		}
	}
	if path, err := exec.LookPath(binary); err == nil {
		return path, nil
	}
	return "", fmt.Errorf("simulate: build %s with 'make simulator' and place it beside the CLI, on PATH, or set SUPERSCHEMATIC_SIMULATE to its path", binary)
}
