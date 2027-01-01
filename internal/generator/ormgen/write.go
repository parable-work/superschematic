package ormgen

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/template"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/goutil"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/profile"
)

// RepositoryOutput wraps one repository with module-level metadata for the
// repository template.
type RepositoryOutput struct {
	Repository
	TypesModule  string
	Timestamp    string
	UUIDGoType   string
	UserIDGoType string

	// RequireUpdatedBy is outputs.sql.requireUpdatedBy (D87): a write that
	// would leave a nullable updatedBy as it was refuses one without a user.
	RequireUpdatedBy bool

	// RulesGoModule is the rules Go module (naming.Naming.RulesGoModule),
	// whose adapter a table whose fields are behaviors runs its writes
	// through (D103).
	RulesGoModule string

	// QueryPackage is ORMOutput.QueryPackage: the filters
	// are in the package query/, so the repository calls their clause
	// builders through filterWhereClause and filterConditions.
	QueryPackage bool

	// HeldByAccess is a repository of a database whose reads keep to the
	// operation's caller (D156, D180, ORMOutput.HeldByAccess).
	HeldByAccess bool

	// HasAudienceLevels is a repository of a database a table of which has
	// an @audience that lists levels (#1324, ORMOutput.HasAudienceLevels).
	HasAudienceLevels bool

	// HasTenancy reports whether the database uses row-level multi-tenancy
	// (#923), and HTTPRuntimeGoModule is the HTTP runtime module path
	// supplying the tenancy package.
	HasTenancy            bool
	HTTPRuntimeGoModule   string
	SchemaRuntimeGoModule string
	DefaultLimit          int
	SearchQueues          map[string]string

	// DefaultNearestK is the rows a SQLite repository's Nearest reads unless
	// told otherwise (ORMOutput.DefaultNearestK, #662).
	DefaultNearestK int

	// HasLinkPairs is ORMOutput.HasLinkPairs.
	HasLinkPairs bool

	// SchemaHasBlindIndexFields reports whether any repository in the schema
	// has a @blindIndex Encrypted<T> field (#661), so filter calls bind the
	// database keyring before evaluating predicates.
	SchemaHasBlindIndexFields bool

	// SQLiteDialect selects the SQLite rendering of a shared template. A
	// repository can have a SQLite model even when rendering Postgres.
	SQLiteDialect bool

	// orm is the ORM the repository is of.
	orm *ORMOutput
}

// ReceiverName names the repository being written.
func (r RepositoryOutput) ReceiverName() string {
	if r.SQLiteDialect {
		return r.TypeName + "SQLiteRepository"
	}
	return r.Name
}

// SearchQueueOf returns the SearchQueue of the repository for typeName, or "".
func (r RepositoryOutput) SearchQueueOf(typeName string) string {
	return r.SearchQueues[typeName]
}

// BehaviorSignals is ORMOutput.BehaviorSignals.
func (r RepositoryOutput) BehaviorSignals() bool { return r.orm.BehaviorSignals() }

// MergeDocumentsHolder is ORMOutput.MergeDocumentsHolder.
func (r RepositoryOutput) MergeDocumentsHolder(documents *sqlutil.MergeDocuments) (Repository, error) {
	return r.orm.MergeDocumentsHolder(documents)
}

// MergeReachesInto is ORMOutput.MergesReachInto of the repository's own merge
// on SQLite.
func (r RepositoryOutput) MergeReachesInto() bool {
	return r.SQLite != nil && mergeReachesInto(r.SQLite.Merge)
}

// HasMergeSearchWakes reports whether any SQLite merge step targets a table
// with a SearchQueue.
func (r RepositoryOutput) HasMergeSearchWakes() bool {
	if r.SQLite == nil || r.SQLite.Merge == nil {
		return false
	}
	for _, step := range r.SQLite.Merge.Steps {
		if r.SearchQueues[step.Source] != "" {
			return true
		}
	}
	return false
}

// VersionGraphOutput wraps one version graph with module-level metadata for
// the version graph facade template.
type VersionGraphOutput struct {
	VersionGraph
	TypesModule string
	UUIDGoType  string
	Naming      naming.Naming
}

// WriteORM writes the generated ORM module into outputDir.
func WriteORM(output *ORMOutput, outputDir string) error {
	return WriteORMWithProfile(output, outputDir, nil, false)
}

// WriteORMWithProfile writes the generated ORM module with shared codegen profiling.
func WriteORMWithProfile(output *ORMOutput, outputDir string, prof *profile.Profiler, skipFormat bool, phasePrefixes ...string) error {
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return fmt.Errorf("failed to create output directory: %w", err)
	}
	generator := codegen.NewFileGenerator(
		templatesFS,
		templateFuncs(),
		codegen.WithProfiler(prof, phasePrefixes...),
		codegen.WithSkipFormat(skipFormat),
	)

	// query.go and search.go go to the package query/ under
	// go.orm_query_package = "on", and the files the other
	// value wrote go.
	queryDir, queryFile, searchFile := outputDir, "query.go", "search.go"
	if output.QueryPackage {
		queryDir = filepath.Join(outputDir, "query")
		queryFile, searchFile = filepath.Join("query", "query.go"), filepath.Join("query", "search.go")
		if err := os.MkdirAll(queryDir, 0o755); err != nil {
			return fmt.Errorf("failed to create query directory: %w", err)
		}
	}
	if err := removeQueryFiles(outputDir, output.QueryPackage); err != nil {
		return err
	}

	write := func(templateName, outputPath string) error {
		return generateFile(generator, templateName, outputPath, output)
	}
	staticFiles := []codegen.ConditionalFile{
		{Condition: true, Template: "database.tmpl", Filename: "database.go"},
		{Condition: true, Template: "interfaces.tmpl", Filename: "interfaces.go"},
		{Condition: true, Template: "query.tmpl", Filename: queryFile},
		{Condition: true, Template: "utils.tmpl", Filename: "utils.go"},
		{Condition: true, Template: "upsert.tmpl", Filename: "upsert.go"},
		{Condition: true, Template: "transaction.tmpl", Filename: "transaction.go"},
		{Condition: true, Template: "module.tmpl", Filename: "go.mod"},
		{Condition: true, Template: "readme.tmpl", Filename: "README.md"},
		{Condition: true, Template: "makefile.tmpl", Filename: "Makefile"},
	}
	if err := codegen.WriteConditionalFilesParallel(staticFiles, outputDir, write); err != nil {
		return err
	}

	if err := cleanStaleRepositoryFiles(outputDir, output.Repositories); err != nil {
		return fmt.Errorf("failed to clean stale repository files: %w", err)
	}
	// Remove a previous build's file when the schema no longer uses its feature.
	optionalFiles := []codegen.ConditionalFile{
		{Condition: len(output.Queues) > 0, Template: "queues.tmpl", Filename: "queues.go"},
		{Condition: len(output.SQLiteQueues()) > 0, Template: "queues_sqlite.tmpl", Filename: "queues_sqlite.go"},
		{Condition: output.HasQueries(), Template: "queries.tmpl", Filename: "queries.go"},
		{Condition: output.HasEncryptedFields, Template: "encrypted.tmpl", Filename: "encrypted.go"},
		{Condition: output.Access != nil, Template: "access.tmpl", Filename: "access.go"},
		{Condition: output.Access != nil && len(output.Access.Resolves) > 0, Template: "audience_resolve.tmpl", Filename: "audience_resolve.go"},
		{Condition: output.Access != nil && output.Access.Teams != "", Template: "teams.tmpl", Filename: "teams.go"},
		{Condition: output.HasSQLiteAccess(), Template: "access_sqlite.tmpl", Filename: "access_sqlite.go"},
		{Condition: output.RowFeatures != nil, Template: "rowrefs.tmpl", Filename: "rowrefs.go"},
		{Condition: output.Share != "", Template: "share.tmpl", Filename: "share.go"},
		{Condition: output.Sharing != nil, Template: "sharing.tmpl", Filename: "sharing.go"},
		{Condition: output.CrossTables != nil, Template: "crosstable.tmpl", Filename: "crosstable.go"},
		{Condition: output.Notifications != nil, Template: "notifications.tmpl", Filename: "notifications.go"},
		{Condition: output.Orchestration != nil, Template: "orchestration.tmpl", Filename: "orchestration.go"},
		{Condition: len(output.AuditChains) > 0, Template: "audit_chain.tmpl", Filename: "audit_chain.go"},
		{Condition: output.SQLite && output.Notifications != nil, Template: "notifications_sqlite.tmpl", Filename: "notifications_sqlite.go"},
		{Condition: output.SQLite && output.Orchestration != nil, Template: "orchestration_sqlite.tmpl", Filename: "orchestration_sqlite.go"},
		{Condition: output.HasFences, Template: "fences.tmpl", Filename: "fences.go"},
		{Condition: output.HasSearch, Template: "search.tmpl", Filename: searchFile},
		{Condition: output.HasVectors, Template: "nearest.tmpl", Filename: "nearest.go"},
		{Condition: output.HasMergeable, Template: "merge.tmpl", Filename: "merge.go"},
		{Condition: output.Rules != nil, Template: "rules.tmpl", Filename: "rules.go"},
		{Condition: len(output.Projections) > 0, Template: "projections.tmpl", Filename: "projections.go"},
	}
	if err := codegen.WriteConditionalFiles(optionalFiles, outputDir, write); err != nil {
		return err
	}
	if err := cleanStaleVersionGraphFiles(outputDir, output.VersionGraphs); err != nil {
		return fmt.Errorf("failed to clean stale version graph files: %w", err)
	}

	// sqlite.go and a sqlite_<table>.go per repository hold the
	// repositories on SQLite for a database that lists the sqlite dialect
	// (D116); any other has none.
	if err := cleanStaleSQLiteFiles(outputDir, output); err != nil {
		return fmt.Errorf("failed to clean stale SQLite files: %w", err)
	}
	if output.HasSQLiteRepositories() {
		if err := generateFile(generator, "sqlite.tmpl", filepath.Join(outputDir, "sqlite.go"), output); err != nil {
			return fmt.Errorf("failed to write sqlite.go: %w", err)
		}
	}

	searchQueues := make(map[string]string, len(output.Repositories))
	for _, repo := range output.Repositories {
		if repo.SearchQueue != "" {
			searchQueues[repo.TypeName] = repo.SearchQueue
		}
	}
	repositoryTasks := make([]func() error, 0, len(output.Repositories))
	queue := func(template, filename string, data any) {
		repositoryTasks = append(repositoryTasks, func() error {
			if err := generateFile(generator, template, filepath.Join(outputDir, filename), data); err != nil {
				return fmt.Errorf("failed to write %s: %w", filename, err)
			}
			return nil
		})
	}
	for _, repo := range output.Repositories {
		repoOutput := RepositoryOutput{
			Repository:            repo,
			TypesModule:           output.TypesModule,
			Timestamp:             output.Timestamp,
			UUIDGoType:            output.UUIDGoType,
			UserIDGoType:          output.UserIDGoType,
			RequireUpdatedBy:      output.Actor.RequireUpdatedBy,
			RulesGoModule:         output.Naming.RulesGoModule,
			HeldByAccess:          output.HeldByAccess(),
			HasAudienceLevels:     output.HasAudienceLevels(),
			HasTenancy:            output.HasTenancy,
			HTTPRuntimeGoModule:   output.Naming.HTTPRuntimeGoModule,
			SchemaRuntimeGoModule: output.Naming.SchemaRuntimeGoModule,
			DefaultLimit:          output.DefaultLimit,
			SearchQueues:          searchQueues,
			DefaultNearestK:       output.DefaultNearestK,
			QueryPackage:          output.QueryPackage,
			orm:                   output,
		}
		repoOutput.SchemaHasBlindIndexFields = output.HasBlindIndexFields
		repoOutput.HasLinkPairs = output.HasLinkPairs()
		queue("repository.tmpl", fmt.Sprintf("repository_%s.go", codegen.ToSnakeCase(repo.TypeName)), repoOutput)
		if output.HasSQLiteRepositories() && repo.SQLite != nil {
			repoOutput.SQLiteDialect = true
			queue("repository_sqlite.tmpl", sqliteRepositoryFileName(repo), repoOutput)
		}
	}
	for _, graph := range output.VersionGraphs {
		queue("versiongraph_graph.tmpl", versionGraphFileName(graph), VersionGraphOutput{
			VersionGraph: graph,
			TypesModule:  output.TypesModule,
			UUIDGoType:   output.UUIDGoType,
			Naming:       output.Naming,
		})
	}
	if err := codegen.RunParallel(repositoryTasks); err != nil {
		return err
	}
	if output.QueryPackage {
		if err := generateFile(generator, "query_exports.tmpl", filepath.Join(queryDir, "exports.go"), output); err != nil {
			return fmt.Errorf("failed to write query/exports.go: %w", err)
		}
		if err := writeQueryAliases(outputDir, queryDir, output.ModulePath+"/query", skipFormat); err != nil {
			return fmt.Errorf("failed to write query_aliases.go: %w", err)
		}
	}
	return nil
}

// removeQueryFiles removes the files the other go.orm_query_package value
// wrote: with the option on, the ORM's package's query.go and search.go;
// with it off, query_aliases.go and the package query/.
func removeQueryFiles(outputDir string, queryPackage bool) error {
	var paths []string
	if queryPackage {
		paths = []string{filepath.Join(outputDir, "query.go"), filepath.Join(outputDir, "search.go")}
	} else {
		queryDir := filepath.Join(outputDir, "query")
		paths = []string{filepath.Join(outputDir, "query_aliases.go"), filepath.Join(queryDir, "query.go"), filepath.Join(queryDir, "search.go"), filepath.Join(queryDir, "exports.go")}
	}
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("failed to remove %s: %w", filepath.Base(path), err)
		}
	}
	queryDir := filepath.Join(outputDir, "query")
	if entries, err := os.ReadDir(queryDir); !queryPackage && err == nil && len(entries) == 0 {
		if err := os.Remove(queryDir); err != nil {
			return fmt.Errorf("failed to remove %s: %w", queryDir, err)
		}
	}
	return nil
}

func versionGraphFileName(graph VersionGraph) string {
	return "versiongraph_" + graph.FileName + ".go"
}

// cleanStaleVersionGraphFiles removes the versiongraph_*.go facades of
// graphs the schema no longer declares, and the versiongraph.go an earlier
// generator wrote the shared engine into.
func cleanStaleVersionGraphFiles(outputDir string, graphs []VersionGraph) error {
	expected := make(map[string]struct{}, len(graphs))
	for _, graph := range graphs {
		expected[versionGraphFileName(graph)] = struct{}{}
	}
	matches, err := filepath.Glob(filepath.Join(outputDir, "versiongraph*.go"))
	if err != nil {
		return err
	}
	for _, match := range matches {
		if _, ok := expected[filepath.Base(match)]; ok {
			continue
		}
		if err := os.Remove(match); err != nil {
			return err
		}
	}
	return nil
}

// sqliteRepositoryFileName is the file of repo's repository on SQLite.
func sqliteRepositoryFileName(repo Repository) string {
	return fmt.Sprintf("sqlite_%s.go", codegen.ToSnakeCase(repo.TypeName))
}

// cleanStaleSQLiteFiles removes sqlite.go and the sqlite_*.go files of
// tables the schema no longer declares, or of a database that no longer
// lists the sqlite dialect.
func cleanStaleSQLiteFiles(outputDir string, output *ORMOutput) error {
	expected := map[string]bool{}
	if output.HasSQLiteRepositories() {
		expected["sqlite.go"] = true
		for _, repo := range output.Repositories {
			expected[sqliteRepositoryFileName(repo)] = true
		}
	}
	matches, err := filepath.Glob(filepath.Join(outputDir, "sqlite*.go"))
	if err != nil {
		return err
	}
	for _, match := range matches {
		if expected[filepath.Base(match)] {
			continue
		}
		if err := os.Remove(match); err != nil {
			return err
		}
	}
	return nil
}

// cleanStaleRepositoryFiles removes repository_*.go files whose table no
// longer exists in the schema.
func cleanStaleRepositoryFiles(outputDir string, repositories []Repository) error {
	expected := make(map[string]struct{}, len(repositories))
	for _, repo := range repositories {
		expected[fmt.Sprintf("repository_%s.go", codegen.ToSnakeCase(repo.TypeName))] = struct{}{}
	}

	matches, err := filepath.Glob(filepath.Join(outputDir, "repository_*.go"))
	if err != nil {
		return err
	}

	for _, match := range matches {
		if _, ok := expected[filepath.Base(match)]; ok {
			continue
		}
		if err := os.Remove(match); err != nil {
			return err
		}
	}

	return nil
}

// generateFile generates a file from an embedded template, running .go
// outputs through gofmt.
func generateFile(generator *codegen.FileGenerator, templateName, outputPath string, data interface{}) error {
	return generator.GenerateFile(
		codegen.NewGoFileConfig(templatesFS, templateName, outputPath, data, nil),
	)
}

func templateFuncs() template.FuncMap {
	return template.FuncMap{
		"toGoName":   codegen.ToPascalCase,
		"lowerFirst": codegen.LowerFirst,
		"trimIDSuffix": func(s string) string {
			return strings.TrimSuffix(s, "ID")
		},
		"sharedOn":       sharedOn,
		"sharingMembers": sharingMembers,
		// goLiteral and goRawString are any text as a Go string literal that
		// holds it as it is (goutil.RawString), and goFormat text inside the
		// format of an fmt call (#1223).
		"goLiteral":   goutil.RawString,
		"goRawString": goutil.RawString,
		"goFormat":    goutil.EscapeFormat,
		// blockCommentText is a name inside a /* */ package comment.
		"blockCommentText": goutil.BlockCommentText,
		"docComment":       docComment,
		"filled":           sqlutil.Filled,
		// The most parameters one statement binds, on Postgres and on a
		// SQLite file.
		"maxParameters":       func() int { return sqlutil.MaxParameters },
		"sqliteMaxParameters": func() int { return sqlutil.SQLiteMaxParameters },
	}
}
