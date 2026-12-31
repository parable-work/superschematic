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

	// orm is the ORM the repository is of.
	orm *ORMOutput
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
	queryDir, queryFile := outputDir, "query.go"
	if output.QueryPackage {
		queryDir, queryFile = filepath.Join(outputDir, "query"), filepath.Join("query", "query.go")
		if err := os.MkdirAll(queryDir, 0o755); err != nil {
			return fmt.Errorf("failed to create query directory: %w", err)
		}
	}
	if err := removeQueryFiles(outputDir, output.QueryPackage); err != nil {
		return err
	}

	staticFiles := []struct {
		template string
		filename string
	}{
		{"database.tmpl", "database.go"},
		{"interfaces.tmpl", "interfaces.go"},
		{"query.tmpl", queryFile},
		{"utils.tmpl", "utils.go"},
		{"upsert.tmpl", "upsert.go"},
		{"transaction.tmpl", "transaction.go"},
		{"module.tmpl", "go.mod"},
		{"readme.tmpl", "README.md"},
		{"makefile.tmpl", "Makefile"},
	}
	staticTasks := make([]func() error, 0, len(staticFiles))
	for _, file := range staticFiles {
		file := file
		staticTasks = append(staticTasks, func() error {
			if err := generateFile(generator, file.template, filepath.Join(outputDir, file.filename), output); err != nil {
				return fmt.Errorf("failed to write %s: %w", file.filename, err)
			}
			return nil
		})
	}
	if err := codegen.RunParallel(staticTasks); err != nil {
		return err
	}

	if err := cleanStaleRepositoryFiles(outputDir, output.Repositories); err != nil {
		return fmt.Errorf("failed to clean stale repository files: %w", err)
	}
	// queues.go enqueues and claims the schema's queues' messages (D53); a
	// schema without one has none, so a file an earlier build wrote goes.
	queuesFile := filepath.Join(outputDir, "queues.go")
	if len(output.Queues) > 0 {
		if err := generateFile(generator, "queues.tmpl", queuesFile, output); err != nil {
			return fmt.Errorf("failed to write queues.go: %w", err)
		}
	} else if err := os.Remove(queuesFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove queues.go: %w", err)
	}
	// queues_sqlite.go claims the queues on SQLite for a database that
	// lists the sqlite dialect (D53, amended); any other has none.
	sqliteQueuesFile := filepath.Join(outputDir, "queues_sqlite.go")
	if len(output.SQLiteQueues()) > 0 {
		if err := generateFile(generator, "queues_sqlite.tmpl", sqliteQueuesFile, output); err != nil {
			return fmt.Errorf("failed to write queues_sqlite.go: %w", err)
		}
	} else if err := os.Remove(sqliteQueuesFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove queues_sqlite.go: %w", err)
	}
	// queries.go runs the declared queries (D86); a schema without one has
	// none, so a file an earlier build wrote goes.
	queriesFile := filepath.Join(outputDir, "queries.go")
	if output.HasQueries() {
		if err := generateFile(generator, "queries.tmpl", queriesFile, output); err != nil {
			return fmt.Errorf("failed to write queries.go: %w", err)
		}
	} else if err := os.Remove(queriesFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove queries.go: %w", err)
	}
	// encrypted.go seals and opens the Encrypted<T> fields (D85); a schema
	// without one has none, so a file an earlier build wrote goes.
	encryptedFile := filepath.Join(outputDir, "encrypted.go")
	if output.HasEncryptedFields {
		if err := generateFile(generator, "encrypted.tmpl", encryptedFile, output); err != nil {
			return fmt.Errorf("failed to write encrypted.go: %w", err)
		}
	} else if err := os.Remove(encryptedFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove encrypted.go: %w", err)
	}
	// access.go holds the caller a database's reads keep to, its grants
	// and its access log (D156, D180); a database without them has none,
	// so a file an earlier build wrote goes.
	accessFile := filepath.Join(outputDir, "access.go")
	if output.Access != nil {
		if err := generateFile(generator, "access.tmpl", accessFile, output); err != nil {
			return fmt.Errorf("failed to write access.go: %w", err)
		}
	} else if err := os.Remove(accessFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove access.go: %w", err)
	}
	// audience_resolve.go resolves the rows whose @audience names a queue
	// (#734); a database with none has none, so a file an earlier build
	// wrote goes.
	audienceResolveFile := filepath.Join(outputDir, "audience_resolve.go")
	if output.Access != nil && len(output.Access.Resolves) > 0 {
		if err := generateFile(generator, "audience_resolve.tmpl", audienceResolveFile, output); err != nil {
			return fmt.Errorf("failed to write audience_resolve.go: %w", err)
		}
	} else if err := os.Remove(audienceResolveFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove audience_resolve.go: %w", err)
	}
	// teams.go reads a caller's teams (#735); a database with none has none,
	// so a file an earlier build wrote goes.
	teamsFile := filepath.Join(outputDir, "teams.go")
	if output.Access != nil && output.Access.Teams != "" {
		if err := generateFile(generator, "teams.tmpl", teamsFile, output); err != nil {
			return fmt.Errorf("failed to write teams.go: %w", err)
		}
	} else if err := os.Remove(teamsFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove teams.go: %w", err)
	}
	// access_sqlite.go holds the same access on SQLite (D182, #611), for a
	// database whose repositories keep to a caller and that lists sqlite.
	accessSQLiteFile := filepath.Join(outputDir, "access_sqlite.go")
	if output.HasSQLiteAccess() {
		if err := generateFile(generator, "access_sqlite.tmpl", accessSQLiteFile, output); err != nil {
			return fmt.Errorf("failed to write access_sqlite.go: %w", err)
		}
	} else if err := os.Remove(accessSQLiteFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove access_sqlite.go: %w", err)
	}
	// rowrefs.go holds a database's references and attachments (D154,
	// D184); a database without them has none, so a file an earlier build
	// wrote goes.
	rowFeaturesFile := filepath.Join(outputDir, "rowrefs.go")
	if output.RowFeatures != nil {
		if err := generateFile(generator, "rowrefs.tmpl", rowFeaturesFile, output); err != nil {
			return fmt.Errorf("failed to write rowrefs.go: %w", err)
		}
	} else if err := os.Remove(rowFeaturesFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove rowrefs.go: %w", err)
	}
	// share.go holds what a database keeps of its share links, invitations
	// and mentions (#1360); a database without them has none, so a file an
	// earlier build wrote goes.
	shareFile := filepath.Join(outputDir, "share.go")
	if output.Share != "" {
		if err := generateFile(generator, "share.tmpl", shareFile, output); err != nil {
			return fmt.Errorf("failed to write share.go: %w", err)
		}
	} else if err := os.Remove(shareFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove share.go: %w", err)
	}
	// sharing.go makes and ends what share.go holds, and reads another
	// person as they would call (#1360); a database whose rows open to
	// nobody but the signed-in has none, so a file an earlier build wrote
	// goes.
	sharingFile := filepath.Join(outputDir, "sharing.go")
	if output.Sharing != nil {
		if err := generateFile(generator, "sharing.tmpl", sharingFile, output); err != nil {
			return fmt.Errorf("failed to write sharing.go: %w", err)
		}
	} else if err := os.Remove(sharingFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove sharing.go: %w", err)
	}
	// crosstable.go holds a database's calendar sources and search index
	// (D152, D155, D187); a database without them has none, so a file an
	// earlier build wrote goes.
	crossTablesFile := filepath.Join(outputDir, "crosstable.go")
	if output.CrossTables != nil {
		if err := generateFile(generator, "crosstable.tmpl", crossTablesFile, output); err != nil {
			return fmt.Errorf("failed to write crosstable.go: %w", err)
		}
	} else if err := os.Remove(crossTablesFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove crosstable.go: %w", err)
	}
	if err := writeNotifications(generator, outputDir, output); err != nil {
		return err
	}
	if err := writeOrchestration(generator, outputDir, output); err != nil {
		return err
	}
	// audit_chain.go holds Append, VerifyChain, and ExportChain for @auditChain
	// and chained @accessLog repositories (#925).
	auditChainFile := filepath.Join(outputDir, "audit_chain.go")
	if len(output.AuditChains) > 0 {
		if err := generateFile(generator, "audit_chain.tmpl", auditChainFile, output); err != nil {
			return fmt.Errorf("failed to write audit_chain.go: %w", err)
		}
	} else if err := os.Remove(auditChainFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove audit_chain.go: %w", err)
	}
	if err := writeNotifierSQLite(generator, outputDir, output); err != nil {
		return err
	}
	// fences.go holds the fences of each table with a @fenced field and
	// the rule by which a write advances them (D119); a schema without one
	// has none, so a file an earlier build wrote goes.
	fencesFile := filepath.Join(outputDir, "fences.go")
	if output.HasFences {
		if err := generateFile(generator, "fences.tmpl", fencesFile, output); err != nil {
			return fmt.Errorf("failed to write fences.go: %w", err)
		}
	} else if err := os.Remove(fencesFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove fences.go: %w", err)
	}
	// search.go writes the words of a filter's SearchText and their LIKE
	// patterns (D62, amended); a schema without search fields has none, so a
	// file an earlier build wrote goes.
	searchFile := filepath.Join(queryDir, "search.go")
	if output.HasSearch {
		if err := generateFile(generator, "search.tmpl", searchFile, output); err != nil {
			return fmt.Errorf("failed to write search.go: %w", err)
		}
	} else if err := os.Remove(searchFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove search.go: %w", err)
	}
	// nearest.go writes a vector's text form and the Nearest of each table
	// with a vector column (D84); a schema without one has none.
	nearestFile := filepath.Join(outputDir, "nearest.go")
	if output.HasVectors {
		if err := generateFile(generator, "nearest.tmpl", nearestFile, output); err != nil {
			return fmt.Errorf("failed to write nearest.go: %w", err)
		}
	} else if err := os.Remove(nearestFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove nearest.go: %w", err)
	}
	// merge.go holds the MergeInto of each table that implements Mergeable
	// (D147); a schema without one has none.
	mergeFile := filepath.Join(outputDir, "merge.go")
	if output.HasMergeable {
		if err := generateFile(generator, "merge.tmpl", mergeFile, output); err != nil {
			return fmt.Errorf("failed to write merge.go: %w", err)
		}
	} else if err := os.Remove(mergeFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove merge.go: %w", err)
	}
	// rules.go embeds the layout of the tables whose fields are behaviors
	// (D103); a schema without one has none.
	rulesFile := filepath.Join(outputDir, "rules.go")
	if output.Rules != nil {
		if err := generateFile(generator, "rules.tmpl", rulesFile, output); err != nil {
			return fmt.Errorf("failed to write rules.go: %w", err)
		}
	} else if err := os.Remove(rulesFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove rules.go: %w", err)
	}
	// projections.go reads the schema's projections with a key (D90); a
	// schema without one has none.
	projectionsFile := filepath.Join(outputDir, "projections.go")
	if len(output.Projections) > 0 {
		if err := generateFile(generator, "projections.tmpl", projectionsFile, output); err != nil {
			return fmt.Errorf("failed to write projections.go: %w", err)
		}
	} else if err := os.Remove(projectionsFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove projections.go: %w", err)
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
	for _, repo := range output.Repositories {
		repo := repo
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
		repositoryTasks = append(repositoryTasks, func() error {
			filename := fmt.Sprintf("repository_%s.go", codegen.ToSnakeCase(repo.TypeName))
			if err := generateFile(generator, "repository.tmpl", filepath.Join(outputDir, filename), repoOutput); err != nil {
				return fmt.Errorf("failed to write %s: %w", filename, err)
			}
			return nil
		})
		if output.HasSQLiteRepositories() && repo.SQLite != nil {
			repositoryTasks = append(repositoryTasks, func() error {
				filename := sqliteRepositoryFileName(repo)
				if err := generateFile(generator, "repository_sqlite.tmpl", filepath.Join(outputDir, filename), repoOutput); err != nil {
					return fmt.Errorf("failed to write %s: %w", filename, err)
				}
				return nil
			})
		}
	}

	for _, graph := range output.VersionGraphs {
		graph := graph
		repositoryTasks = append(repositoryTasks, func() error {
			filename := versionGraphFileName(graph)
			graphOutput := VersionGraphOutput{
				VersionGraph: graph,
				TypesModule:  output.TypesModule,
				UUIDGoType:   output.UUIDGoType,
				Naming:       output.Naming,
			}
			if err := generateFile(generator, "versiongraph_graph.tmpl", filepath.Join(outputDir, filename), graphOutput); err != nil {
				return fmt.Errorf("failed to write %s: %w", filename, err)
			}
			return nil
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
		codegen.NewGoFileConfig(templatesFS, templateName, outputPath, data, templateFuncs()),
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
