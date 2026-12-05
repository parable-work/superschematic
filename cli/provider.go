package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/providertest"
)

func newProviderCmd(_ *app) *cobra.Command {
	providerCmd := &cobra.Command{
		Use:   "provider",
		Short: "Validate and test runtime provider implementations (D159, #930)",
	}
	testCmd := &cobra.Command{
		Use:   "test",
		Short: "Run black-box provider conformance suites",
	}
	testCmd.AddCommand(newProviderTestSandboxCmd())
	providerCmd.AddCommand(testCmd)
	return providerCmd
}

func newProviderTestSandboxCmd() *cobra.Command {
	var (
		providerPath string
		timeout      time.Duration
		idleSeconds  int
		ttlSeconds   int
		jsonOutput   bool
	)
	cmd := &cobra.Command{
		Use:   "sandbox",
		Short: "Run the SandboxProvider and RemoteAgentLauncher conformance suite (#930)",
		Long: `Validates a SandboxProvider or RemoteAgentLauncher executable (or the built-in
local-process reference provider with --provider builtin) against all 7
mandatory safety and lifecycle invariants:

  1. protocol-negotiation-fail-closed
  2. secret-containment
  3. process-tree-containment
  4. output-cap-enforcement
  5. single-instance-convergence
  6. idle-self-reaping
  7. substrate-ttl-backstop`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(providerPath) == "" {
				return errors.New("--provider is required (pass a provider executable path or \"builtin\")")
			}
			var (
				target providertest.Target
				err    error
			)
			if providerPath == "builtin" || providerPath == "local" {
				target = providertest.NewLocalProvider()
			} else {
				target, err = providertest.OpenExecProvider(providerPath)
				if err != nil {
					return err
				}
			}
			defer func() { _ = target.Close() }()

			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			report := providertest.RunSandboxSuite(ctx, target, providertest.SuiteOptions{
				Timeout:             timeout,
				IdleShutdownSeconds: idleSeconds,
				TTLBackstopSeconds:  ttlSeconds,
			})

			if jsonOutput {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				if err := enc.Encode(report); err != nil {
					return err
				}
			} else {
				out := cmd.OutOrStdout()
				_, _ = fmt.Fprintf(out, "SandboxProvider conformance suite (%s): %d passed, %d failed (%s)\n",
					providerPath, report.Passed, report.Failed, report.Duration.Round(time.Millisecond))
				for _, r := range report.Results {
					mark := "PASS"
					if !r.Passed {
						mark = "FAIL"
					}
					if r.Detail != "" {
						_, _ = fmt.Fprintf(out, "  [%s] %s (%s): %s\n", mark, r.Name, r.Duration.Round(time.Millisecond), r.Detail)
					} else {
						_, _ = fmt.Fprintf(out, "  [%s] %s (%s)\n", mark, r.Name, r.Duration.Round(time.Millisecond))
					}
				}
			}

			if !report.OK() {
				return fmt.Errorf("sandbox provider conformance failed: %d/%d checks failed", report.Failed, len(report.Results))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&providerPath, "provider", "builtin", `Provider executable path to test, or "builtin" for the built-in local-process provider`)
	cmd.Flags().DurationVar(&timeout, "timeout", 120*time.Second, "Maximum duration for the conformance suite")
	cmd.Flags().IntVar(&idleSeconds, "idle-seconds", 3, "idleShutdownSeconds used in the idle-self-reaping test")
	cmd.Flags().IntVar(&ttlSeconds, "ttl-seconds", 2, "maxLifetimeSeconds used in the substrate-ttl-backstop test")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Emit conformance report as JSON")
	return cmd
}
