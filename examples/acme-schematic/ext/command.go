package ext

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/generator"

	"github.com/parable-work/superschematic/registry"
)

// describeCommand is the subcommand the extension contributes through
// cli.CommandProvider. The core assembles its registry per command from the
// naming file each command resolves, so a subcommand that needs the
// registry assembles its own the same way: generator.Assemble with the
// extension. describe prints what the binary knows, which is the first
// thing to check when a schema is rejected.
func describeCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "describe [<schemas-root>]",
		Short: "List the kinds, generators, documents, auth providers, checks, tool invocation policy and behaviors this binary registers",
		Long: `describe assembles the registry the way build does, with the naming file at
<schemas-root>/superschematic.toml (or the defaults when no root is given),
and prints every kind with its generator pipeline, every document, every
output key, every auth provider, every check with its kinds, the tool
invocation policy and every behavior.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			names := registry.DefaultNaming()
			if len(args) == 1 {
				loaded, err := registry.LoadNaming(args[0])
				if err != nil {
					return err
				}
				names = loaded
			}
			reg, err := generator.Assemble(names, Extension{})
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "extensions: %s\n", strings.Join(reg.Extensions(), ", "))
			_, _ = fmt.Fprintf(out, "kinds: %s\n", strings.Join(reg.Kinds(), ", "))
			for _, kind := range reg.Kinds() {
				var gens []string
				for _, gen := range reg.Pipeline(kind) {
					gens = append(gens, gen.Name)
				}
				_, _ = fmt.Fprintf(out, "  %s: %s\n", kind, strings.Join(gens, " -> "))
			}
			var docs []string
			for _, doc := range reg.Documents() {
				docs = append(docs, doc.Name+" ("+doc.File+")")
			}
			_, _ = fmt.Fprintf(out, "documents: %s\n", strings.Join(docs, ", "))
			_, _ = fmt.Fprintf(out, "output keys: %s\n", strings.Join(reg.OutputKeys(), ", "))
			_, _ = fmt.Fprintf(out, "auth providers: %s (selected: %s)\n", strings.Join(reg.AuthProviders(), ", "), names.AuthProvider)
			var checks []string
			seen := map[string]bool{}
			for _, kind := range reg.Kinds() {
				for _, check := range reg.Checks(kind) {
					if seen[check.Name] {
						continue
					}
					seen[check.Name] = true
					kinds := "every kind"
					if len(check.Kinds) > 0 {
						kinds = strings.Join(check.Kinds, ", ")
					}
					checks = append(checks, check.Name+" ("+kinds+")")
				}
			}
			_, _ = fmt.Fprintf(out, "checks: %s\n", strings.Join(checks, ", "))
			policy := reg.ToolInvocationPolicy()
			_, _ = fmt.Fprintf(out, "tool invocation policy: %s (%s; default %s)\n", policy.Key, strings.Join(policy.Values, ", "), policy.Default)
			_, _ = fmt.Fprintf(out, "behaviors: %s\n", strings.Join(reg.BehaviorNames(), ", "))
			return nil
		},
	}
}
