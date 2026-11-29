package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/sqlmigrate"
)

type migrateAnalyzeFlags struct {
	from             string
	fromRef          string
	renames          []string
	readers          []string
	dialect          string
	namingPath       string
	sqlPath          string
	allow            []string
	allowDestructive bool
	json             bool
}

func newMigrateAnalyzeCmd(a *app) *cobra.Command {
	flags := &migrateAnalyzeFlags{}
	cmd := &cobra.Command{
		Use:   "analyze [<service-dir>]",
		Short: "Classify a schema migration as safe, warn, or blocked and compute its migrationHash",
		Long: `analyze inspects a DB service migration (planned against --from or --from-ref)
or a raw SQL migration file (--sql <file.sql | ->), classifies additive vs.
warning vs. destructive DDL, and computes a deterministic sha256 migrationHash
for deploy approval pinning.

Exits 1 when the verdict is "blocked" (unallowed destructive DDL), and 0 when
"safe" or "warn".

Examples:
  superschematic migrate analyze ./schemas/services/shop-db --from-ref origin/main --json
  superschematic migrate analyze --sql ./migrations/0042_drop_legacy.sql --json
  superschematic migrate analyze --sql ./migrations/0042_drop_legacy.sql --allow-destructive`,
		Args: func(cmd *cobra.Command, args []string) error {
			if flags.sqlPath != "" {
				if len(args) > 0 {
					return fmt.Errorf("--sql reads SQL from a file or stdin; pass no service directory with it")
				}
				return nil
			}
			return cobra.ExactArgs(1)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			servicePath := ""
			if len(args) == 1 {
				servicePath = args[0]
			}
			return runMigrateAnalyze(cmd, a, flags, servicePath)
		},
	}
	cmd.Flags().StringVar(&flags.from, "from", "", "previous version: another checkout of the service directory, or a model JSON file")
	cmd.Flags().StringVar(&flags.fromRef, "from-ref", "", "previous version: the service as it is at this git ref")
	cmd.Flags().StringArrayVar(&flags.renames, "rename", nil, "a rename: old=new for a table, oldTable.oldColumn=newTable.newColumn for a column (repeatable)")
	cmd.Flags().StringArrayVar(&flags.readers, "reader", nil, "an API or General service directory outside the schemas root whose @source views read the database (repeatable)")
	cmd.Flags().StringVar(&flags.dialect, "dialect", string(sqlmigrate.Postgres), "the database dialect: postgres or sqlite")
	cmd.Flags().StringVar(&flags.sqlPath, "sql", "", "analyze a raw SQL migration file (or - for stdin) instead of planning a service directory")
	cmd.Flags().StringArrayVar(&flags.allow, "allow", nil, "explicit finding or hazard ID allowed to bypass blocking (repeatable)")
	cmd.Flags().BoolVar(&flags.allowDestructive, "allow-destructive", false, "downgrade destructive findings from blocked to warn after explicit operator acknowledgement")
	cmd.Flags().BoolVar(&flags.json, "json", false, "print the safety report as JSON instead of markdown")
	addNamingFlag(cmd, &flags.namingPath, "(default <service-dir>/../../superschematic.toml)")
	return cmd
}

func runMigrateAnalyze(cmd *cobra.Command, a *app, flags *migrateAnalyzeFlags, servicePath string) error {
	opts := sqlmigrate.SafetyOptions{
		Allow:            flags.allow,
		AllowDestructive: flags.allowDestructive,
	}

	var report *sqlmigrate.SafetyReport
	if flags.sqlPath != "" {
		var raw []byte
		var err error
		if flags.sqlPath == "-" {
			raw, err = io.ReadAll(cmd.InOrStdin())
		} else {
			raw, err = os.ReadFile(flags.sqlPath)
		}
		if err != nil {
			return fmt.Errorf("--sql: %w", err)
		}
		report = sqlmigrate.AnalyzeSQL(string(raw), opts)
	} else {
		plan, err := planServiceForAnalyze(cmd, a, flags, servicePath)
		if err != nil {
			return err
		}
		report, err = sqlmigrate.AnalyzePlan(plan, opts)
		if err != nil {
			return err
		}
	}

	if flags.json {
		encoded, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s\n", encoded); err != nil {
			return err
		}
	} else {
		if _, err := io.WriteString(cmd.OutOrStdout(), report.Markdown); err != nil {
			return err
		}
	}

	if report.Verdict == sqlmigrate.SafetyBlocked {
		return &ExitError{
			Code: 1,
			Err:  fmt.Errorf("migrate analyze: %s", report.Summary),
		}
	}
	return nil
}

func planServiceForAnalyze(cmd *cobra.Command, a *app, flags *migrateAnalyzeFlags, servicePath string) (*sqlmigrate.Plan, error) {
	if flags.from != "" && flags.fromRef != "" {
		return nil, fmt.Errorf("--from and --from-ref both name the previous version; give one")
	}
	var dialect sqlmigrate.Dialect
	switch d := sqlmigrate.Dialect(flags.dialect); d {
	case sqlmigrate.Postgres, sqlmigrate.SQLite:
		dialect = d
	default:
		return nil, fmt.Errorf("--dialect %q: want postgres or sqlite", flags.dialect)
	}
	var renames []sqlmigrate.Rename
	for _, value := range flags.renames {
		r, err := sqlmigrate.ParseRename(value)
		if err != nil {
			return nil, fmt.Errorf("--rename: %w", err)
		}
		renames = append(renames, r)
	}

	svc, err := a.openService(servicePath, flags.namingPath)
	if err != nil {
		return nil, err
	}
	current, err := openSchemaVersion(filepath.Dir(svc.dir), svc.names, svc.reg)
	if err != nil {
		return nil, err
	}
	defer current.close()
	service, err := current.serviceAt(svc.dir)
	if err != nil {
		return nil, err
	}
	if err := current.requireDatabase(service); err != nil {
		return nil, err
	}
	name := service.Name
	if err := current.requireDialect(name, dialect); err != nil {
		return nil, err
	}
	toModel, err := current.model(name, dialect)
	if err != nil {
		return nil, err
	}

	planFlags := &migratePlanFlags{
		from:       flags.from,
		fromRef:    flags.fromRef,
		readers:    flags.readers,
		namingPath: flags.namingPath,
	}
	prev, err := openPrevious(cmd, a, planFlags, current, name, dialect)
	if err != nil {
		return nil, err
	}
	defer prev.close()
	readers, err := openReaders(a, planFlags, current)
	if err != nil {
		return nil, err
	}

	fromModel := prev.model
	if prev.found {
		if fromModel, err = prev.version.model(name, dialect); err != nil {
			return nil, fmt.Errorf("%s: %w", prev.label, err)
		}
	}

	var before, after [][]sqlmigrate.Read
	if prev.version != nil {
		reads, err := prev.version.reads(name, fromModel)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", prev.label, err)
		}
		before = append(before, reads)
	}
	reads, err := current.reads(name, toModel)
	if err != nil {
		return nil, err
	}
	after = append(after, reads)
	for _, reader := range readers {
		readsFrom, err := sqlmigrate.SourceReads(reader, name, fromModel)
		if err != nil {
			return nil, fmt.Errorf("--reader %s: %w", reader.Name, err)
		}
		readsTo, err := sqlmigrate.SourceReads(reader, name, toModel)
		if err != nil {
			return nil, fmt.Errorf("--reader %s: %w", reader.Name, err)
		}
		merged := sqlmigrate.MergeReads(readsFrom, readsTo)
		before = append(before, merged)
		after = append(after, merged)
	}

	return sqlmigrate.Diff(fromModel, toModel, sqlmigrate.Options{
		Renames:       renames,
		ReadersBefore: sqlmigrate.MergeReads(before...),
		ReadersAfter:  sqlmigrate.MergeReads(after...),
	})
}
