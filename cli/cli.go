// Package cli is the superschematic command line as a library. A binary is one call:
//
//	cli.New(cli.Config{}).Execute()
//
// links the core alone; cli.New(cli.Config{}, ext.Extension{}) links an
// extension. Every command assembles its registry per invocation from the
// naming file it resolves (generator.Assemble with the extensions given
// here), so the same command tree serves a core-only binary and one that
// carries extensions. A binary hands the error Execute returns to Exit.
//
// Design: docs/extension-model.md section 3.9.
package cli

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/buildcache"
	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/release"
	"github.com/parable-work/superschematic/registry"
)

// Config sets what a binary says about itself. The zero value is the
// superschematic core.
type Config struct {
	// Name is the command name in usage text. Empty means "superschematic".
	Name string
	// Short and Long replace the root command's descriptions when set.
	Short string
	Long  string
	// ToolDigest, when set, is the tool component of every build-all cache
	// key in place of a hash of the running executable. A distribution sets
	// it to a digest of everything that shapes its outputs: its extension
	// sources and the superschematic version it links. Two builds with the
	// same digest then share cache entries even when their executables
	// differ, as builds from two checkouts do. A digest that misses a
	// changed input hands out stale entries. Empty keeps the executable
	// hash. The value applies to the whole process: New sets it.
	// docs/extension-model.md section 7.4.
	ToolDigest string
}

// CommandProvider is the optional interface an extension implements to
// contribute subcommands. The registry is assembled per command from the
// naming file that command resolves, so subcommands cannot come from it;
// they hang off the extension value itself and are added to the root at
// New.
type CommandProvider interface {
	Commands() []*cobra.Command
}

// app is what every command closes over: the extensions to link when it
// assembles its registry.
type app struct {
	exts []registry.Extension
}

// New builds the root command with check, build, build-all, migrate,
// json-schema, format, behaviors, env, catalog, init, new, stack,
// identity and tasks, plus the subcommands of any extension that implements
// CommandProvider, and the --version flag.
func New(cfg Config, exts ...registry.Extension) *cobra.Command {
	name := cfg.Name
	if name == "" {
		name = "superschematic"
	}
	short := cfg.Short
	if short == "" {
		short = "Generate code from TypeScript/JSON/YAML schemas"
	}
	long := cfg.Long
	if long == "" {
		long = fmt.Sprintf(`%s reads schema service directories (schema.config.{ts,json,yaml} plus
src/*.schema.{ts,json,yaml}) into the Schema IR and runs the generators the
schema's kind and the config's outputs block select. Names and paths come from
superschematic.toml at the schemas root; extensions linked into the binary add
kinds, decorators, documents, generators, auth providers and subcommands.`, name)
	}
	buildcache.SetToolDigest(cfg.ToolDigest)
	a := &app{exts: exts}
	root := &cobra.Command{
		Use:           name,
		Short:         short,
		Long:          long,
		SilenceUsage:  true,
		SilenceErrors: true,
		// --version prints `<name> version <release>`, 0.0.0 for a binary
		// built from a checkout: what the release workflow and a generated
		// workflow check a binary they install against (D47, amended).
		Version: release.Current().CLIVersion(),
	}
	root.AddCommand(newCheckCmd(a))
	root.AddCommand(newBuildCmd(a))
	root.AddCommand(newBuildAllCmd(a))
	root.AddCommand(newExportCmd(a))
	root.AddCommand(newImportCmd(a))
	root.AddCommand(newMigrateCmd(a))
	root.AddCommand(newQueriesCmd(a))
	root.AddCommand(newJSONSchemaCmd(a))
	root.AddCommand(newFormatCmd(a))
	root.AddCommand(newBehaviorsCmd(a))
	root.AddCommand(newSimulateCmd())
	root.AddCommand(newStackCmd(a))
	root.AddCommand(newIdentityCmd(a))
	root.AddCommand(newErasureCmd(a))
	root.AddCommand(newEnvCmd(a))
	root.AddCommand(newCatalogCmd(a))
	root.AddCommand(newInitCmd(a))
	root.AddCommand(newNewCmd(a))
	root.AddCommand(newTasksCmd(a))
	root.AddCommand(newBuilderCmd(a))
	root.AddCommand(newConformanceCmd(a))
	root.AddCommand(newAuditCmd(a))
	root.AddCommand(newProviderCmd(a))
	for _, ext := range exts {
		if provider, ok := ext.(CommandProvider); ok {
			root.AddCommand(provider.Commands()...)
		}
	}
	return root
}

// ExitError is a failure the command already reported: a program it ran,
// such as superschematic-identity, wrote why on standard error and exited
// with Code. A binary exits with Code and prints nothing more, as Exit does.
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string { return e.Err.Error() }

func (e *ExitError) Unwrap() error { return e.Err }

// Exit ends the process for err, the error Execute returned: an *ExitError
// exits with its code, its program having said why, and any other error is
// printed on standard error and exits 1.
//
//	if err := cli.New(cli.Config{}).Execute(); err != nil {
//		cli.Exit(err)
//	}
func Exit(err error) {
	var exit *ExitError
	if errors.As(err, &exit) {
		os.Exit(exit.Code)
	}
	_, _ = fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}

// resolveRegistry assembles the registry a command threads through the
// loader and generators: the core kinds and generators, the extensions the
// binary carries, then Finalize (which rejects a naming file whose
// auth_provider names a provider no linked extension registered).
func (a *app) resolveRegistry(names registry.Naming) (*registry.Registry, error) {
	return generator.Assemble(names, a.exts...)
}
