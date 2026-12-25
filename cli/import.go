package cli

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/imports"
)

type importSyncFlags struct {
	check            bool
	cacheRoot        string
	namingPath       string
	allowInsecureOCI bool
}

func newImportCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "import",
		Short: "Resolve, lock, and inspect cross-repository Superschematic imports",
	}
	cmd.AddCommand(newImportSyncCmd(a))
	cmd.AddCommand(newImportListCmd(a))
	return cmd
}

func newImportSyncCmd(a *app) *cobra.Command {
	flags := &importSyncFlags{}
	cmd := &cobra.Command{
		Use:   "sync [schemas-root]",
		Short: "Fetch [imports] declared in superschematic.toml, update superschematic.lock, and materialize TypeScript sentinels",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			schemasRoot := "."
			if len(args) == 1 {
				schemasRoot = args[0]
			}
			return runImportSync(cmd, a, flags, schemasRoot)
		},
	}
	cmd.Flags().BoolVar(&flags.check, "check", false, "verify superschematic.lock is current without writing files")
	cmd.Flags().StringVar(&flags.cacheRoot, "cache-root", "", "override local import cache directory")
	cmd.Flags().BoolVar(&flags.allowInsecureOCI, "allow-insecure-oci", false, "allow plain HTTP for localhost OCI registries")
	addNamingFlag(cmd, &flags.namingPath, "(default <schemas-root>/superschematic.toml)")
	return cmd
}

func runImportSync(cmd *cobra.Command, _ *app, flags *importSyncFlags, schemasRootArg string) error {
	schemasRoot, err := filepath.Abs(schemasRootArg)
	if err != nil {
		return fmt.Errorf("resolving schemas root: %w", err)
	}
	names, err := resolveNaming(flags.namingPath, schemasRoot)
	if err != nil {
		return err
	}
	if len(names.Imports) == 0 {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "No [imports] declared in %s\n", schemasRoot)
		return nil
	}

	resolved, _, err := imports.ResolveAll(cmd.Context(), imports.ResolveOptions{
		SchemasRoot:      schemasRoot,
		Naming:           names,
		CacheRoot:        flags.cacheRoot,
		Sync:             !flags.check,
		Check:            flags.check,
		Materialize:      !flags.check,
		AllowInsecureOCI: flags.allowInsecureOCI,
		Log:              cmd.ErrOrStderr(),
	})
	if err != nil {
		return err
	}

	for _, alias := range slices.Sorted(maps.Keys(resolved)) {
		imp := resolved[alias]
		suffix := ""
		if imp.Overridden {
			suffix = " (local override)"
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  %s: %s (%d services, %s)%s\n",
			alias, imp.Lock.Kind, len(imp.Bundle.Services), imp.Lock.ContentSHA256, suffix)
	}
	if flags.check {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s is up to date (%d imports)\n", imports.LockFileName, len(resolved))
	} else {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Synced %d imports into %s\n", len(resolved), filepath.Join(schemasRoot, imports.LockFileName))
	}
	return nil
}

func newImportListCmd(a *app) *cobra.Command {
	var namingPath string
	cmd := &cobra.Command{
		Use:   "list [schemas-root]",
		Short: "List [imports] declared in superschematic.toml",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			schemasRoot := "."
			if len(args) == 1 {
				schemasRoot = args[0]
			}
			abs, err := filepath.Abs(schemasRoot)
			if err != nil {
				return err
			}
			names, err := resolveNaming(namingPath, abs)
			if err != nil {
				return err
			}
			if len(names.Imports) == 0 {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "No [imports] declared in %s\n", abs)
				return nil
			}
			lock, _ := imports.ReadLockFile(abs)
			for _, alias := range slices.Sorted(maps.Keys(names.Imports)) {
				cfg := names.Imports[alias]
				target := cfg.OCI
				if cfg.Git != "" {
					target = cfg.Git + "@" + cfg.Rev
				} else if cfg.Path != "" {
					target = cfg.Path
				}
				locked := "unlocked"
				if lock != nil {
					if e, ok := lock.Imports[alias]; ok {
						locked = e.ContentSHA256
					}
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\t%s\n", alias, cfg.Kind(), target, locked)
			}
			return nil
		},
	}
	addNamingFlag(cmd, &namingPath, "(default <schemas-root>/superschematic.toml)")
	return cmd
}
