package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/jsonschemas"
	"github.com/parable-work/superschematic/internal/loader/tsreader"
	"github.com/parable-work/superschematic/internal/loader/verify"
	"github.com/parable-work/superschematic/internal/sentinel"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// runCheckCommand runs `check` with args and returns its stdout and error.
func runCheckCommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	root := New(Config{})
	root.SetOut(&out)
	root.SetErr(new(bytes.Buffer))
	root.SetArgs(append([]string{"check"}, args...))
	err := root.Execute()
	return out.String(), err
}

// checkJSON runs `check --json` with args and decodes its document.
func checkJSON(t *testing.T, args ...string) (checkReport, error) {
	t.Helper()
	out, err := runCheckCommand(t, append([]string{"--json"}, args...)...)
	return decodeCheckReport(t, out), err
}

// decodeCheckReport decodes a document of check --json, which the schema
// json-schema --check-report prints describes.
func decodeCheckReport(t *testing.T, document string) checkReport {
	t.Helper()
	schema, err := jsonschemas.Compile("superschematic://cli/check-report.schema.json", checkReportSchema)
	require.NoError(t, err)
	require.NoError(t, jsonschemas.Validate(schema, []byte(document)), document)
	var report checkReport
	require.NoError(t, json.Unmarshal([]byte(document), &report), document)
	require.Equal(t, checkReportVersion, report.Version)
	return report
}

func serviceStatuses(report checkReport) map[string]string {
	statuses := map[string]string{}
	for _, service := range report.Services {
		statuses[service.Name] = service.Status
	}
	return statuses
}

// TestCheckPassesACleanTreeAndWritesNoOutputs: a check loads every service
// under a services root, reports each ok, and writes nothing under the
// output root.
func TestCheckPassesACleanTreeAndWritesNoOutputs(t *testing.T) {
	servicesRoot := prepareTSServicesRoot(t, "fixture-chain-base", "fixture-chain-common", "fixture-chain-db", "fixture-chain-api")

	out, err := runCheckCommand(t, servicesRoot)
	require.NoError(t, err, out)
	assert.Regexp(t, `^Checked 4 schema services in \d+ms: ok\n$`, out)
	assert.NoDirExists(t, filepath.Join(filepath.Dir(servicesRoot), "dist"))
	assert.FileExists(t, filepath.Join(servicesRoot, "fixture-chain-api", "src", "service.generated.ts"), "a check writes the sentinels a build writes")

	// A schemas root names its services root.
	out, err = runCheckCommand(t, filepath.Dir(servicesRoot))
	require.NoError(t, err, out)
	assert.Contains(t, out, "Checked 4 schema services")
}

// TestCheckReportsEachErrorWithItsLocation: --json lists every error with
// its service, file, line, column, severity and message, marks each
// failing service, and the command exits 1.
func TestCheckReportsEachErrorWithItsLocation(t *testing.T) {
	servicesRoot := prepareTSServicesRoot(t, "fixture-db", "broken-type-error", "broken-illegal-import")

	report, err := checkJSON(t, servicesRoot)
	var exit *ExitError
	require.ErrorAs(t, err, &exit)
	assert.Equal(t, 1, exit.Code)

	assert.False(t, report.OK)
	assert.Equal(t, 2, report.Errors)
	assert.ElementsMatch(t, []string{"fixture-db", "broken-type-error", "broken-illegal-import"}, report.Checked)
	assert.Equal(t, map[string]string{"fixture-db": "ok", "broken-type-error": "error", "broken-illegal-import": "error"}, serviceStatuses(report))

	byService := map[string]checkDiagnostic{}
	for _, d := range report.Diagnostics {
		byService[d.Service] = d
	}
	illegal := byService["broken-illegal-import"]
	assert.Equal(t, checkDiagnostic{
		Service:  "broken-illegal-import",
		File:     filepath.Join(servicesRoot, "broken-illegal-import", "src", "illegal.schema.ts"),
		Line:     2,
		Column:   1,
		Severity: "error",
		Message:  "a General schema cannot import @superschematic/db",
	}, illegal)
	typeError := byService["broken-type-error"]
	assert.Equal(t, filepath.Join(servicesRoot, "broken-type-error", "src", "broken.schema.ts"), typeError.File)
	assert.Equal(t, 4, typeError.Line)
	assert.Contains(t, typeError.Message, "has no exported member 'DoesNotExist'")

	// The text form writes each as a compiler does, then a summary.
	out, err := runCheckCommand(t, servicesRoot)
	require.Error(t, err)
	assert.Contains(t, out, filepath.Join(servicesRoot, "broken-illegal-import", "src", "illegal.schema.ts")+":2:1: error: a General schema cannot import @superschematic/db\n")
	assert.Contains(t, out, ": 2 errors; failed: ")
}

// TestCheckOfAServiceChecksItsDependencies: given a service directory,
// check loads the service and every service it depends on, and no other.
func TestCheckOfAServiceChecksItsDependencies(t *testing.T) {
	servicesRoot := prepareTSServicesRoot(t, "fixture-chain-base", "fixture-chain-common", "fixture-chain-db", "fixture-chain-api", "broken-type-error")

	report, err := checkJSON(t, filepath.Join(servicesRoot, "fixture-chain-db"))
	require.NoError(t, err)
	assert.True(t, report.OK)
	assert.Equal(t, []string{"fixture-chain-base", "fixture-chain-common", "fixture-chain-db"}, report.Checked)
	assert.Len(t, report.Services, 3)
}

// TestCheckBlocksAServiceOnTheDependencyItReads: a service whose load reads
// a dependency that fails is blocked by it, and the dependency's errors
// are reported once, as the dependency's, located in its data-form file.
func TestCheckBlocksAServiceOnTheDependencyItReads(t *testing.T) {
	servicesRoot := prepareTSServicesRoot(t, "fixture-user-model-db", "fixture-user-routes-api")
	users := filepath.Join(servicesRoot, "fixture-user-model-db", "src", "users.schema.json")
	require.NoError(t, os.WriteFile(users, []byte(`{"types": `), 0o644))

	report, err := checkJSON(t, servicesRoot)
	require.Error(t, err)
	assert.Equal(t, map[string]string{"fixture-user-model-db": "error", "fixture-user-routes-api": "blocked"}, serviceStatuses(report))
	for _, service := range report.Services {
		if service.Name == "fixture-user-routes-api" {
			assert.Equal(t, []string{"fixture-user-model-db"}, service.BlockedBy)
		}
	}
	require.NotEmpty(t, report.Diagnostics)
	for _, d := range report.Diagnostics {
		assert.Equal(t, "fixture-user-model-db", d.Service, d.Message)
		assert.Equal(t, users, d.File, d.Message)
	}

	out, _ := runCheckCommand(t, servicesRoot)
	assert.Contains(t, out, "blocked: fixture-user-routes-api (by fixture-user-model-db)")
}

// TestCheckReportsWarningsWithoutFailing: a verification warning is a
// diagnostic of its own severity, located in its file, and leaves the
// check ok.
func TestCheckReportsWarningsWithoutFailing(t *testing.T) {
	servicesRoot := filepath.Join(t.TempDir(), "schemas", "services")
	service := filepath.Join(servicesRoot, "temp-api")
	require.NoError(t, os.MkdirAll(filepath.Join(service, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(service, "schema.config.json"), []byte(`{"name": "temp-api", "kind": "API", "outputs": {}}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(service, "src", "a.schema.json"), []byte(`{
		"types": {
			"Tenant": {
				"name": "Tenant",
				"role": "EmbeddedStruct",
				"fields": [
					{"name": "id", "typeRef": {"name": "string"}, "required": true},
					{"name": "name", "typeRef": {"name": "string"}, "required": true, "sourceMustProject": true}
				]
			},
			"TenantView": {
				"name": "TenantView",
				"role": "APIView",
				"source": {"target": "temp-api.Tenant"},
				"fields": [{"name": "id", "typeRef": {"name": "string"}, "required": true}]
			}
		}
	}`), 0o644))

	report, err := checkJSON(t, servicesRoot)
	require.NoError(t, err)
	assert.True(t, report.OK)
	assert.Equal(t, 1, report.Warnings)
	require.Len(t, report.Diagnostics, 1)
	assert.Equal(t, "warning", report.Diagnostics[0].Severity)
	assert.Equal(t, filepath.Join(service, "src", "a.schema.json"), report.Diagnostics[0].File)
	assert.Contains(t, report.Diagnostics[0].Message, "TenantView omits temp-api.Tenant.name")
}

// TestCheckResolvesWhatItChecks: a service directory, a services root, a
// schemas root, and with no argument the working directory or
// ./schemas/services.
func TestCheckResolvesWhatItChecks(t *testing.T) {
	project := t.TempDir()
	services := filepath.Join(project, "schemas", "services")
	service := filepath.Join(services, "shop-db")
	require.NoError(t, os.MkdirAll(service, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(service, "schema.config.json"), []byte(`{}`), 0o644))

	for _, tc := range []struct {
		cwd, path, root, service string
	}{
		{project, service, services, service},
		{project, services, services, ""},
		{project, filepath.Join(project, "schemas"), services, ""},
		{project, "", services, ""},
		{filepath.Join(project, "schemas"), "", services, ""},
		{service, "", services, service},
	} {
		t.Run(fmt.Sprintf("%s in %s", tc.path, tc.cwd), func(t *testing.T) {
			t.Chdir(tc.cwd)
			root, target, err := resolveCheckTarget(tc.path)
			require.NoError(t, err)
			assert.Equal(t, evalSymlinks(t, tc.root), evalSymlinks(t, root))
			if tc.service == "" {
				assert.Empty(t, target)
			} else {
				assert.Equal(t, evalSymlinks(t, tc.service), evalSymlinks(t, target))
			}
		})
	}
	_, _, err := resolveCheckTarget(filepath.Join(project, "missing"))
	assert.ErrorContains(t, err, "directory not found")
}

func evalSymlinks(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	require.NoError(t, err)
	return resolved
}

// TestDiagnosticsOfKeepsEachLocation: a load's error tree splits into its
// findings, each located where the loader or a data-form reader put it,
// and a failed dependency becomes a blocking edge, not a finding.
func TestDiagnosticsOfKeepsEachLocation(t *testing.T) {
	dir := filepath.FromSlash("/schemas/services/shop-db")
	blocked := map[string]bool{}
	err := errors.Join(
		fmt.Errorf("reading config: %w", tsreader.SchemaErrorList{{File: "/abs/schema.config.ts", Line: 3, Col: 16, Msg: "bad config"}}),
		&verify.Diagnostic{Severity: verify.SeverityError, File: "src/a.schema.ts", Msg: "file-level"},
		errors.New("src/b.schema.yaml: line 2: mapping values are not allowed\nin this context"),
		errors.New("src/c.schema.json:4:2: positioned"),
		fmt.Errorf("shop-api: reading the authDb shop-db: %w", &dependencyFailedError{name: "shop-db"}),
		errors.New("shop-db: type Order: unknown type Money"),
	)

	got := diagnosticsOf(err, dir, blocked)
	assert.Equal(t, []checkDiagnostic{
		{File: "/abs/schema.config.ts", Line: 3, Column: 16, Severity: "error", Message: "bad config"},
		{File: filepath.Join(dir, "src", "a.schema.ts"), Severity: "error", Message: "file-level"},
		{File: filepath.Join(dir, "src", "b.schema.yaml"), Severity: "error", Message: "line 2: mapping values are not allowed\nin this context"},
		{File: filepath.Join(dir, "src", "c.schema.json"), Line: 4, Column: 2, Severity: "error", Message: "positioned"},
		{Severity: "error", Message: "shop-db: type Order: unknown type Money"},
	}, got)
	assert.Equal(t, map[string]bool{"shop-db": true}, blocked)
}

// TestCheckWatchRechecksWhatAnEditAffects: --watch checks every service,
// then on each edit re-checks the edited service and its dependents only,
// writing one JSON document per line, and stops when its context ends.
func TestCheckWatchRechecksWhatAnEditAffects(t *testing.T) {
	servicesRoot := prepareTSServicesRoot(t, "fixture-chain-base", "fixture-chain-common", "fixture-chain-db", "fixture-chain-api", "fixture-db")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &lockedBuffer{}
	root := New(Config{})
	root.SetOut(out)
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"check", "--watch", "--json", "--interval", "20ms", servicesRoot})
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()

	next := watchReports(t, out)
	first := next()
	assert.True(t, first.OK)
	assert.Len(t, first.Checked, 5)

	// An edit to fixture-chain-common re-checks it and the services that
	// depend on it, not fixture-chain-base or fixture-db.
	schemaFile := firstSchemaFile(t, filepath.Join(servicesRoot, "fixture-chain-common"))
	original, err := os.ReadFile(schemaFile)
	require.NoError(t, err)
	writeByRename(t, schemaFile, append(append([]byte(nil), original...), "\nexport abstract class Broken { value: NoSuchType; }\n"...))
	broken := next()
	assert.False(t, broken.OK)
	assert.Equal(t, []string{"fixture-chain-common", "fixture-chain-db", "fixture-chain-api"}, broken.Checked)
	assert.Equal(t, []string{schemaFile}, broken.Changed)
	assert.Equal(t, "error", serviceStatuses(broken)["fixture-chain-common"])
	assert.Equal(t, "ok", serviceStatuses(broken)["fixture-db"], "a service the edit cannot change keeps its last result")
	require.NotEmpty(t, broken.Diagnostics)
	assert.Contains(t, broken.Diagnostics[0].Message, "NoSuchType")

	writeByRename(t, schemaFile, original)
	fixed := next()
	assert.True(t, fixed.OK, "%+v", fixed.Diagnostics)

	// An edit to a service nothing depends on re-checks that service alone.
	dbFile := firstSchemaFile(t, filepath.Join(servicesRoot, "fixture-db"))
	writeByRename(t, dbFile, append(mustRead(t, dbFile), "\n"...))
	assert.Equal(t, []string{"fixture-db"}, next().Checked)

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err, "an interrupted watch ends cleanly")
	case <-time.After(10 * time.Second):
		t.Fatal("check --watch did not stop when its context ended")
	}
}

// TestCheckWatchOfAnEditThatAffectsNothingNamed: --watch of one service
// prints a document for an edit to one it does not depend on, which checked
// no service: an empty list, as the document's schema has it.
func TestCheckWatchOfAnEditThatAffectsNothingNamed(t *testing.T) {
	servicesRoot := prepareTSServicesRoot(t, "fixture-chain-base", "fixture-db")
	ctx, cancel := context.WithCancel(context.Background())
	out := &lockedBuffer{}
	root := New(Config{})
	root.SetOut(out)
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"check", "--watch", "--json", "--interval", "20ms", filepath.Join(servicesRoot, "fixture-db")})
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	next := watchReports(t, out)
	assert.Equal(t, []string{"fixture-db"}, next().Checked)
	other := firstSchemaFile(t, filepath.Join(servicesRoot, "fixture-chain-base"))
	writeByRename(t, other, append(mustRead(t, other), "\n"...))
	report := next()
	assert.True(t, report.OK)
	assert.Equal(t, []string{other}, report.Changed)
	assert.Equal(t, map[string]string{"fixture-db": "ok"}, serviceStatuses(report))
	assert.Contains(t, out.String(), `"checked":[]`)
}

// watchReports returns a function that waits for the next document a
// watch writes to out and decodes it.
func watchReports(t *testing.T, out *lockedBuffer) func() checkReport {
	read := 0
	return func() checkReport {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			scanner := bufio.NewScanner(strings.NewReader(out.String()))
			scanner.Buffer(nil, 1<<20)
			var lines []string
			for scanner.Scan() {
				lines = append(lines, scanner.Text())
			}
			if len(lines) > read {
				read++
				return decodeCheckReport(t, lines[read-1])
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("no watch result after %d; output:\n%s", read, out.String())
		return checkReport{}
	}
}

// TestCheckWatchPassesOverWhatACheckWrites: the sentinel, the generated
// tables and their lines in the service's index that the first check wrote
// are no edit, so the next document is the next edit's.
func TestCheckWatchPassesOverWhatACheckWrites(t *testing.T) {
	servicesRoot := prepareTSServicesRoot(t, "fixture-version-graph-db")
	service := filepath.Join(servicesRoot, "fixture-version-graph-db")
	for _, written := range []string{sentinel.GeneratedFile, sentinel.TablesFile} {
		require.NoError(t, os.Remove(filepath.Join(service, filepath.FromSlash(written))))
	}
	index := filepath.Join(service, filepath.FromSlash(sentinel.IndexFile))
	require.NoError(t, os.WriteFile(index, []byte("export const own = 1;"), 0o644))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &lockedBuffer{}
	root := New(Config{})
	root.SetOut(out)
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"check", "--watch", "--json", "--interval", "20ms", servicesRoot})
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()

	next := watchReports(t, out)
	require.True(t, next().OK)
	for _, written := range []string{sentinel.GeneratedFile, sentinel.TablesFile} {
		require.FileExists(t, filepath.Join(service, filepath.FromSlash(written)))
	}
	require.Contains(t, string(mustRead(t, index)), "./tables.generated")
	time.Sleep(200 * time.Millisecond)
	edited := firstSchemaFile(t, service)
	writeByRename(t, edited, append(mustRead(t, edited), "\n"...))
	assert.Equal(t, []string{edited}, next().Changed)
	cancel()
	require.NoError(t, <-done)
}

// TestCheckWatchFollowsARemovedReExport: taking the line a check maintains
// out of a service's index, or removing an index that holds nothing else, is
// an edit, and the check of it writes the line back. That it does is none.
func TestCheckWatchFollowsARemovedReExport(t *testing.T) {
	const line = "export * from \"./service.generated\";\n"
	services := prepareStackServicesRoot(t)
	index := filepath.Join(services, "shop-api", "src", "index.ts")
	managed := filepath.Join(services, "shop-media", "src", "index.ts")
	require.NoError(t, os.WriteFile(managed, []byte(line), 0o644))
	ctx, cancel := context.WithCancel(context.Background())
	out := &lockedBuffer{}
	root := New(Config{}, &stacktest.Extension{})
	root.SetOut(out)
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"check", "--watch", "--json", "--interval", "20ms", services})
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	next := watchReports(t, out)
	first := next()
	require.True(t, first.OK, "%+v", first.Diagnostics)

	schema := filepath.Join(services, "shop-stack", "src", "stack.schema.ts")
	for _, take := range []struct {
		path string
		out  func()
	}{
		{index, func() {
			content := mustRead(t, index)
			require.Contains(t, string(content), line)
			writeByRename(t, index, bytes.Replace(content, []byte(line), nil, 1))
		}},
		{managed, func() { require.NoError(t, os.Remove(managed)) }},
		{managed, func() { writeByRename(t, managed, nil) }},
	} {
		// Twice, since the line is back after the first.
		for range 2 {
			take.out()
			report := next()
			assert.Equal(t, []string{take.path}, report.Changed)
			assert.True(t, report.OK, "%+v", report.Diagnostics)
			require.Contains(t, string(mustRead(t, take.path)), line)
		}
		time.Sleep(100 * time.Millisecond)
		writeByRename(t, schema, append(mustRead(t, schema), "// edited\n"...))
		report := next()
		assert.Equal(t, []string{schema}, report.Changed, "the line the check wrote is an edit")
		assert.True(t, report.OK, "%+v", report.Diagnostics)
	}

	// Of a service that does not load, the line stays out, and the index is
	// not checked again until an edit.
	api := firstSchemaFile(t, filepath.Dir(filepath.Dir(index)))
	whole := mustRead(t, api)
	writeByRename(t, api, append(bytes.Clone(whole), "\nexport abstract class Broken { value: NoSuchType; }\n"...))
	require.False(t, next().OK)
	writeByRename(t, index, bytes.Replace(mustRead(t, index), []byte(line), nil, 1))
	assert.Equal(t, []string{index}, next().Changed)
	time.Sleep(100 * time.Millisecond)
	writeByRename(t, api, whole)
	report := next()
	assert.Equal(t, []string{api}, report.Changed)
	assert.True(t, report.OK, "%+v", report.Diagnostics)
	assert.Contains(t, string(mustRead(t, index)), line)
}

// TestTheDocumentedVSCodeTaskReadsAWatch: the problem matchers of the task
// the CLI reference gives take every finding check --watch prints that
// names a file, and no other line, and its patterns tell where one check's
// findings begin and end.
func TestTheDocumentedVSCodeTaskReadsAWatch(t *testing.T) {
	type pattern struct {
		Kind                                  string
		Regexp                                *regexp.Regexp
		File, Line, Column, Severity, Message int
	}
	var documented struct {
		Tasks []struct {
			Command        string
			Args           []string
			ProblemMatcher []struct {
				Pattern    pattern
				Background struct {
					BeginsPattern, EndsPattern *regexp.Regexp
				}
			}
		}
	}
	page := string(mustRead(t, filepath.Join("..", "docs", "src", "content", "docs", "reference", "cli.md")))
	for _, block := range strings.Split(page, "```json\n")[1:] {
		block, _, _ = strings.Cut(block, "```")
		if strings.Contains(block, "problemMatcher") {
			require.NoError(t, json.Unmarshal([]byte(block), &documented), block)
		}
	}
	require.Len(t, documented.Tasks, 1)
	task := documented.Tasks[0]
	require.Equal(t, []string{"check", "--watch"}, task.Args)
	require.Len(t, task.ProblemMatcher, 2)

	// A TypeScript service with an error at a position, a JSON one with an
	// error that has none, and one with two warnings, one accepted.
	servicesRoot := prepareTSServicesRoot(t, "fixture-db")
	edited := firstSchemaFile(t, filepath.Join(servicesRoot, "fixture-db"))
	original := mustRead(t, edited)
	located := append(append([]byte(nil), original...), "\nexport abstract class Broken { value: NoSuchType; }\n"...)
	writeJSONService(t, servicesRoot, "shop-db", `{"name": "shop-db", "kind": "DB", "outputs": {"types": {"go": {"enabled": true}}}}`, `{"types": {"Product": {"name": "Product", "role": "Nothing"}}}`)
	view := func(name string) string {
		return fmt.Sprintf(`%q: {"name": %q, "role": "APIView", "source": {"target": "temp-api.Tenant"}, "fields": [{"name": "id", "typeRef": {"name": "string"}, "required": true}]}`, name, name)
	}
	writeJSONService(t, servicesRoot, "temp-api", `{"name": "temp-api", "kind": "API", "outputs": {}}`, `{"types": {
		"Tenant": {"name": "Tenant", "role": "EmbeddedStruct", "fields": [
			{"name": "id", "typeRef": {"name": "string"}, "required": true},
			{"name": "name", "typeRef": {"name": "string"}, "required": true, "sourceMustProject": true}]},
		`+view("TenantView")+`, `+view("OtherView")+`}}`)
	writeAccepted(t, servicesRoot, `{"accepted": [{"service": "temp-api", "message": "OtherView omits", "reason": "private (see #12), kept"}]}`)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &lockedBuffer{}
	root := New(Config{})
	root.SetOut(out)
	root.SetErr(new(bytes.Buffer))
	root.SetArgs(append(append([]string(nil), task.Args...), "--interval", "20ms", servicesRoot))
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()

	// problems is what VS Code shows of the lines of each check: the first
	// ends with no beginning.
	problems := func(check int) []string {
		t.Helper()
		ends := task.ProblemMatcher[0].Background.EndsPattern
		require.Eventually(t, func() bool {
			n := 0
			for line := range strings.Lines(out.String()) {
				if ends.MatchString(line) {
					n++
				}
			}
			return n > check
		}, 20*time.Second, 10*time.Millisecond, "check %d did not end", check)
		var found []string
		at, inside := 0, true
		for line := range strings.Lines(out.String()) {
			line = strings.TrimSuffix(line, "\n")
			for _, matcher := range task.ProblemMatcher {
				if matcher.Background.BeginsPattern.MatchString(line) {
					inside, found = true, nil
				}
			}
			for _, matcher := range task.ProblemMatcher {
				m := matcher.Pattern.Regexp.FindStringSubmatch(line)
				if m == nil {
					continue
				}
				require.True(t, inside, "%q is outside a check", line)
				where := m[matcher.Pattern.File]
				if matcher.Pattern.Kind != "file" {
					where += ":" + m[matcher.Pattern.Line] + ":" + m[matcher.Pattern.Column]
				}
				found = append(found, where+" "+m[matcher.Pattern.Severity]+" "+m[matcher.Pattern.Message])
			}
			if ends.MatchString(line) {
				if at == check {
					return found
				}
				at, inside = at+1, false
			}
		}
		return nil
	}

	shop, temp := filepath.Join(servicesRoot, "shop-db", "src", "service.schema.json"), filepath.Join(servicesRoot, "temp-api", "src", "service.schema.json")
	always := []string{shop + " error ", temp + " warning OtherView omits", temp + " warning TenantView omits"}
	expect := func(check int, want ...string) {
		t.Helper()
		got := problems(check)
		require.Len(t, got, len(want), "%s\nin:\n%s", strings.Join(got, "\n"), out.String())
		for _, prefix := range want {
			assert.True(t, slices.ContainsFunc(got, func(p string) bool { return strings.HasPrefix(p, prefix) }), "no problem %q in:\n%s", prefix, strings.Join(got, "\n"))
		}
	}
	expect(0, always...)
	writeByRename(t, edited, located)
	line := strings.Count(string(original), "\n") + 2
	expect(1, append([]string{fmt.Sprintf("%s:%d:39 error ", edited, line)}, always...)...)
	writeByRename(t, edited, original)
	expect(2, always...)
	cancel()
	require.NoError(t, <-done)
}

// firstSchemaFile returns the first *.schema.ts file of a service.
func firstSchemaFile(t *testing.T, service string) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(service, "src", "*.schema.ts"))
	require.NoError(t, err)
	require.NotEmpty(t, files)
	return files[0]
}

// writeByRename replaces path's content as an editor saves it, so a poll
// never sees the file half written.
func writeByRename(t *testing.T, path string, data []byte) {
	t.Helper()
	tmp := filepath.Join(filepath.Dir(path), ".edit.tmp")
	require.NoError(t, os.WriteFile(tmp, data, 0o644))
	require.NoError(t, os.Rename(tmp, path))
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

// writeJSONService writes a JSON-form schema service under servicesRoot.
func writeJSONService(t *testing.T, servicesRoot, name, configJSON, schemaJSON string) string {
	t.Helper()
	dir := filepath.Join(servicesRoot, name)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "schema.config.json"), []byte(configJSON), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "src", "service.schema.json"), []byte(schemaJSON), 0o644))
	return dir
}

// TestCheckCatchesGeneratorOnlyMistakes asserts that both `check` and
// `check --json` exit 1 and report errors without writing anything under dist/
// for mistakes that previously only surfaced during build (#649):
//   - duplicate visible @mcp handle,
//   - duplicate case-insensitive @mcp display name (@docs title),
//   - handler name collision across operations,
//   - a @worker referencing a non-@queue class of its DB,
//   - a @deriver referencing a non-Derived table of its DB,
//   - a missing dependency outputs.types.<lang> switch (both imported types
//     and a TypeScript worker/deriver DB),
//   - a DB with Encrypted<T> fields whose config names no key, and an API
//     on it whose @envVars lacks the secret the DB's config names (D85).
func TestCheckCatchesGeneratorOnlyMistakes(t *testing.T) {
	assertCheckFails := func(t *testing.T, servicesRoot, failingService, wantSubstring string) {
		t.Helper()

		report, err := checkJSON(t, servicesRoot)
		var exit *ExitError
		require.ErrorAs(t, err, &exit)
		assert.Equal(t, 1, exit.Code)
		assert.False(t, report.OK)
		assert.GreaterOrEqual(t, report.Errors, 1)
		assert.Equal(t, "error", serviceStatuses(report)[failingService])
		found := false
		for _, d := range report.Diagnostics {
			if d.Service == failingService && d.Severity == "error" && strings.Contains(d.Message, wantSubstring) {
				found = true
			}
		}
		assert.True(t, found, "missing diagnostic containing %q for %s in %+v", wantSubstring, failingService, report.Diagnostics)
		assert.NoDirExists(t, filepath.Join(filepath.Dir(servicesRoot), "dist"))

		out, err := runCheckCommand(t, servicesRoot)
		var textExit *ExitError
		require.ErrorAs(t, err, &textExit)
		assert.Equal(t, 1, textExit.Code)
		assert.Contains(t, out, wantSubstring)
		assert.NoDirExists(t, filepath.Join(filepath.Dir(servicesRoot), "dist"))
	}

	t.Run("duplicate MCP handle", func(t *testing.T) {
		servicesRoot := filepath.Join(t.TempDir(), "schemas", "services")
		writeJSONService(t, servicesRoot, "shop-api",
			`{"name": "shop-api", "kind": "API", "outputs": {"types": {"go": {"enabled": true}}, "api": {"enabled": true}}}`,
			`{
				"operationSets": [{
					"name": "OrderQueries",
					"operations": [
						{
							"name": "getOrder",
							"typeRef": {"name": "string"},
							"required": true,
							"httpMethod": "GET",
							"restPath": "orders/{id}",
							"arguments": [{"name": "id", "typeRef": {"name": "string"}, "required": true}],
							"docs": {"title": "Get an order", "description": "Fetch an order.", "capability": "orders.read", "lifecycle": "active", "visibility": "public", "mappingStatus": "mapped", "replayMode": "read_only"},
							"mcp": {"handle": "get_order", "hidden": false}
						},
						{
							"name": "listOrders",
							"typeRef": {"name": "string"},
							"required": true,
							"httpMethod": "GET",
							"restPath": "orders",
							"docs": {"title": "List orders", "description": "List orders.", "capability": "orders.read", "lifecycle": "active", "visibility": "public", "mappingStatus": "mapped", "replayMode": "read_only"},
							"mcp": {"handle": "get_order", "hidden": false}
						}
					]
				}]
			}`)
		assertCheckFails(t, servicesRoot, "shop-api", `MCP handle collision: "get_order"`)
	})

	t.Run("duplicate MCP display name", func(t *testing.T) {
		servicesRoot := filepath.Join(t.TempDir(), "schemas", "services")
		writeJSONService(t, servicesRoot, "shop-api",
			`{"name": "shop-api", "kind": "API", "outputs": {"types": {"go": {"enabled": true}}, "api": {"enabled": true}}}`,
			`{
				"operationSets": [{
					"name": "OrderQueries",
					"operations": [
						{
							"name": "getOrder",
							"typeRef": {"name": "string"},
							"required": true,
							"httpMethod": "GET",
							"restPath": "orders/{id}",
							"arguments": [{"name": "id", "typeRef": {"name": "string"}, "required": true}],
							"docs": {"title": "Get an order", "description": "Fetch an order.", "capability": "orders.read", "lifecycle": "active", "visibility": "public", "mappingStatus": "mapped", "replayMode": "read_only"},
							"mcp": {"handle": "get_order", "hidden": false}
						},
						{
							"name": "listOrders",
							"typeRef": {"name": "string"},
							"required": true,
							"httpMethod": "GET",
							"restPath": "orders",
							"docs": {"title": "GET AN ORDER", "description": "List orders.", "capability": "orders.read", "lifecycle": "active", "visibility": "public", "mappingStatus": "mapped", "replayMode": "read_only"},
							"mcp": {"handle": "list_orders", "hidden": false}
						}
					]
				}]
			}`)
		assertCheckFails(t, servicesRoot, "shop-api", `MCP display name collision: "GET AN ORDER"`)
	})

	t.Run("handler name collision", func(t *testing.T) {
		servicesRoot := filepath.Join(t.TempDir(), "schemas", "services")
		writeJSONService(t, servicesRoot, "shop-api",
			`{"name": "shop-api", "kind": "API", "outputs": {"types": {"go": {"enabled": true}}, "api": {"enabled": true}}}`,
			`{
				"operationSets": [
					{
						"name": "OrderQueries",
						"operations": [{
							"name": "getOrder",
							"typeRef": {"name": "string"},
							"required": true,
							"httpMethod": "GET",
							"restPath": "orders/read"
						}]
					},
					{
						"name": "OrderMutations",
						"operations": [{
							"name": "getOrder",
							"typeRef": {"name": "string"},
							"required": true,
							"httpMethod": "POST",
							"restPath": "orders/fetch"
						}]
					}
				]
			}`)
		assertCheckFails(t, servicesRoot, "shop-api", `handler name collision: "OrderGetOrderHandler"`)
	})

	t.Run("worker referencing non-queue class", func(t *testing.T) {
		servicesRoot := filepath.Join(t.TempDir(), "schemas", "services")
		writeJSONService(t, servicesRoot, "shop-db",
			`{"name": "shop-db", "kind": "DB", "outputs": {"types": {"go": {"enabled": true}}}}`,
			`{
				"types": {
					"Order": {
						"name": "Order",
						"role": "DBTable",
						"fields": [{"name": "id", "typeRef": {"name": "string"}, "required": true, "key": true}]
					},
					"OrderPlaced": {
						"name": "OrderPlaced",
						"role": "EmbeddedStruct",
						"queue": {},
						"fields": [{"name": "orderId", "typeRef": {"name": "string"}, "required": true}]
					}
				}
			}`)
		writeJSONService(t, servicesRoot, "shop-api",
			`{"name": "shop-api", "kind": "API", "dependencies": [{"name": "shop-db", "kind": "DB"}], "outputs": {"types": {"go": {"enabled": true}}, "api": {"enabled": true}}}`,
			`{
				"imports": [{"package": "@schemas/shop-db", "types": ["Order"]}],
				"workers": [{"name": "FulfilOrders", "queue": "Order"}]
			}`)
		assertCheckFails(t, servicesRoot, "shop-api", "worker FulfilOrders of shop-api handles Order, which is no @queue class of shop-db")
	})

	t.Run("deriver referencing non-Derived table", func(t *testing.T) {
		servicesRoot := prepareTSServicesRoot(t, "fixture-derived-db", "fixture-derived-api")
		ticketsFile := filepath.Join(servicesRoot, "fixture-derived-api", "src", "tickets.schema.ts")
		data := mustRead(t, ticketsFile)
		updated := strings.Replace(string(data), `schemas: ["Ticket"]`, `schemas: ["Note"]`, 1)
		require.NotEqual(t, string(data), updated)
		require.NoError(t, os.WriteFile(ticketsFile, []byte(updated), 0o644))
		assertCheckFails(t, servicesRoot, "fixture-derived-api", "deriver TriageTickets of fixture-derived-api fills the derived fields of Note, which is no table of fixture-derived-db that implements Derived (its tables that do: Ticket)")
	})

	t.Run("missing dependency outputs.types switch for imported types", func(t *testing.T) {
		servicesRoot := prepareDependencyTypesRoot(t)
		assertCheckFails(t, servicesRoot, "shop-orders", "enable outputs.types.python and outputs.types.rust in shop-common")
	})

	t.Run("missing dependency outputs.types.typescript for TypeScript API worker", func(t *testing.T) {
		servicesRoot := filepath.Join(t.TempDir(), "schemas", "services")
		writeJSONService(t, servicesRoot, "shop-db",
			`{"name": "shop-db", "kind": "DB", "outputs": {"types": {"go": {"enabled": true}}}}`,
			`{
				"types": {
					"OrderPlaced": {
						"name": "OrderPlaced",
						"role": "EmbeddedStruct",
						"queue": {},
						"fields": [{"name": "orderId", "typeRef": {"name": "string"}, "required": true}]
					}
				}
			}`)
		writeJSONService(t, servicesRoot, "shop-api",
			`{"name": "shop-api", "kind": "API", "dependencies": [{"name": "shop-db", "kind": "DB"}], "outputs": {"types": {"typescript": {"enabled": true}}, "api": {"enabled": true, "language": "TYPESCRIPT"}}}`,
			`{
				"imports": [{"package": "@schemas/shop-db", "types": ["OrderPlaced"]}],
				"workers": [{"name": "FulfilOrders", "queue": "OrderPlaced"}]
			}`)
		assertCheckFails(t, servicesRoot, "shop-api", "enable outputs.types.typescript in shop-db's config")
	})

	vaultDB := `{
		"types": {
			"PlaidItem": {
				"name": "PlaidItem",
				"role": "DBTable",
				"fields": [
					{"name": "id", "typeRef": {"name": "string"}, "required": true, "key": true},
					{"name": "accessToken", "typeRef": {"name": "string"}, "required": true, "encryptedAtRest": true}
				]
			}
		}
	}`

	t.Run("Encrypted<T> fields without outputs.sql.encryption.key", func(t *testing.T) {
		servicesRoot := filepath.Join(t.TempDir(), "schemas", "services")
		writeJSONService(t, servicesRoot, "vault-db",
			`{"name": "vault-db", "kind": "DB", "outputs": {"types": {"go": {"enabled": true}}}}`, vaultDB)
		assertCheckFails(t, servicesRoot, "vault-db", "vault-db has Encrypted<T> fields, whose keys come from an @envVars Secret<string> its config names; set outputs.sql.encryption.key in vault-db's config")
	})

	t.Run("API on an encrypted database without the key in its @envVars", func(t *testing.T) {
		servicesRoot := filepath.Join(t.TempDir(), "schemas", "services")
		writeJSONService(t, servicesRoot, "vault-db",
			`{"name": "vault-db", "kind": "DB", "outputs": {"types": {"go": {"enabled": true}}, "sql": {"encryption": {"key": "VaultKeys.VAULT_DB_FIELD_KEYS"}}}}`, vaultDB)
		writeJSONService(t, servicesRoot, "vault-api",
			`{"name": "vault-api", "kind": "API", "dependencies": [{"name": "vault-db", "kind": "DB"}], "outputs": {"types": {"go": {"enabled": true}}, "api": {"enabled": true}}}`,
			`{
				"operationSets": [{
					"name": "VaultQueries",
					"operations": [{"name": "ping", "typeRef": {"name": "string"}, "required": true, "httpMethod": "GET", "restPath": "ping"}]
				}]
			}`)
		assertCheckFails(t, servicesRoot, "vault-api", "vault-api opens the ORM of vault-db, whose Encrypted<T> fields take their keys from the secret VaultKeys.VAULT_DB_FIELD_KEYS (outputs.sql.encryption.key in vault-db's config), and its @envVars class holds no field VAULT_DB_FIELD_KEYS")

		// Declaring the secret the database's config names is the fix the
		// error names, and the check passes.
		writeJSONService(t, servicesRoot, "vault-api",
			`{"name": "vault-api", "kind": "API", "dependencies": [{"name": "vault-db", "kind": "DB"}], "outputs": {"types": {"go": {"enabled": true}}, "api": {"enabled": true}}}`,
			`{
				"types": {
					"VaultKeys": {
						"name": "VaultKeys",
						"role": "EmbeddedStruct",
						"envVars": true,
						"fields": [{"name": "VAULT_DB_FIELD_KEYS", "typeRef": {"name": "string"}, "required": true, "secret": true}]
					}
				},
				"operationSets": [{
					"name": "VaultQueries",
					"operations": [{"name": "ping", "typeRef": {"name": "string"}, "required": true, "httpMethod": "GET", "restPath": "ping"}]
				}]
			}`)
		report, err := checkJSON(t, servicesRoot)
		require.NoError(t, err, "%+v", report.Diagnostics)
		assert.True(t, report.OK)
	})
}

// TestCheckReportsScaffoldWarningsWithoutFailingOrWriting (D100, D101):
// `check` and `check --json` inspect existing scaffold manifests (site and
// TypeScript package.json, Rust implementation and app Cargo.toml, Go
// per-API and enclosing go.mod) and emit warnings pointing at each manifest
// while leaving report.OK true, exiting 0, and writing nothing under dist/
// or into the manifests.
func TestCheckReportsScaffoldWarningsWithoutFailingOrWriting(t *testing.T) {
	simpleOp := `{
		"operationSets": [{
			"name": "OrderQueries",
			"operations": [{
				"name": "ping",
				"typeRef": {"name": "string"},
				"required": true,
				"httpMethod": "GET",
				"restPath": "ping"
			}]
		}]
	}`

	t.Run("site missing SDK dependency and unchecked build", func(t *testing.T) {
		repoRoot := t.TempDir()
		servicesRoot := filepath.Join(repoRoot, "schemas", "services")
		writeJSONService(t, servicesRoot, "shop-api",
			`{"name": "shop-api", "kind": "API", "outputs": {"types": {"typescript": {"enabled": true}}, "sdk": {"typescript": {"enabled": true}}}}`,
			simpleOp)
		siteDir := filepath.Join(servicesRoot, "shop-web")
		require.NoError(t, os.MkdirAll(siteDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(siteDir, "schema.config.json"),
			[]byte(`{"name": "shop-web", "kind": "Site", "calls": [{"name": "shop-api", "kind": "API"}]}`), 0o644))

		// Before any site scaffold exists, check emits no warnings.
		report, err := checkJSON(t, servicesRoot)
		require.NoError(t, err)
		assert.True(t, report.OK)
		assert.Equal(t, 0, report.Warnings)
		assert.NoDirExists(t, filepath.Join(repoRoot, "schemas", "dist"))

		manifest := filepath.Join(repoRoot, "web", "shop-web", "package.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(manifest), 0o755))
		content := `{
  "name": "@schemas/shop-web-site",
  "private": true,
  "scripts": {
    "build": "rm -rf dist && bun build ./index.html --outdir=dist --public-path=/ --minify"
  },
  "dependencies": {}
}
`
		require.NoError(t, os.WriteFile(manifest, []byte(content), 0o644))

		report, err = checkJSON(t, servicesRoot)
		require.NoError(t, err)
		assert.True(t, report.OK)
		assert.Equal(t, 0, report.Errors)
		assert.Equal(t, 2, report.Warnings)
		require.Len(t, report.Diagnostics, 2)
		for _, d := range report.Diagnostics {
			assert.Equal(t, "shop-web", d.Service)
			assert.Equal(t, "warning", d.Severity)
			assert.Equal(t, manifest, d.File)
		}
		assert.Contains(t, report.Diagnostics[0].Message, "@schemas/shop-api-sdk")
		assert.Contains(t, report.Diagnostics[1].Message, "D101")
		assert.NoDirExists(t, filepath.Join(repoRoot, "schemas", "dist"))
		assert.Equal(t, content, string(mustRead(t, manifest)))

		out, err := runCheckCommand(t, servicesRoot)
		require.NoError(t, err, out)
		assert.Contains(t, out, manifest+": warning:")
		assert.Contains(t, out, "ok, 2 warnings")
	})

	t.Run("TypeScript implementation package.json", func(t *testing.T) {
		repoRoot := t.TempDir()
		servicesRoot := filepath.Join(repoRoot, "schemas", "services")
		writeJSONService(t, servicesRoot, "shop-api",
			`{"name": "shop-api", "kind": "API", "outputs": {"types": {"typescript": {"enabled": true}}, "api": {"enabled": true, "language": "TYPESCRIPT"}}}`,
			simpleOp)

		manifest := filepath.Join(repoRoot, "typescript", "shop-api", "package.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(manifest), 0o755))
		content := `{"name": "@schemas/shop-api-implementation", "dependencies": {}}` + "\n"
		require.NoError(t, os.WriteFile(manifest, []byte(content), 0o644))

		report, err := checkJSON(t, servicesRoot)
		require.NoError(t, err)
		assert.True(t, report.OK)
		assert.Equal(t, 1, report.Warnings)
		require.Len(t, report.Diagnostics, 1)
		assert.Equal(t, "shop-api", report.Diagnostics[0].Service)
		assert.Equal(t, "warning", report.Diagnostics[0].Severity)
		assert.Equal(t, manifest, report.Diagnostics[0].File)
		assert.Contains(t, report.Diagnostics[0].Message, "@schemas/shop-api-api")
		assert.NoDirExists(t, filepath.Join(repoRoot, "schemas", "dist"))
		assert.Equal(t, content, string(mustRead(t, manifest)))
	})

	t.Run("Rust implementation and app Cargo.toml", func(t *testing.T) {
		repoRoot := t.TempDir()
		servicesRoot := filepath.Join(repoRoot, "schemas", "services")
		require.NoError(t, os.MkdirAll(filepath.Join(repoRoot, "schemas"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(repoRoot, "schemas", "superschematic.toml"),
			[]byte("[paths]\nhttp_runtime_rust = \"runtime/http/rust\"\n"), 0o644))
		writeJSONService(t, servicesRoot, "shop-api",
			`{"name": "shop-api", "kind": "API", "outputs": {"types": {"rust": {"enabled": true}}, "api": {"enabled": true, "language": "RUST"}}}`,
			`{
				"operationSets": [{
					"name": "OrderQueries",
					"operations": [{
						"name": "ping",
						"typeRef": {"name": "string"},
						"required": true,
						"httpMethod": "GET",
						"restPath": "ping"
					}]
				}],
				"apps": [{"name": "Backoffice"}]
			}`)

		implManifest := filepath.Join(repoRoot, "rust", "shop-api", "Cargo.toml")
		require.NoError(t, os.MkdirAll(filepath.Dir(implManifest), 0o755))
		require.NoError(t, os.WriteFile(implManifest, []byte("[package]\nname = \"schemas-shop-api-implementation\"\nversion = \"0.1.0\"\nedition = \"2021\"\n\n[dependencies]\n"), 0o644))

		appManifest := filepath.Join(repoRoot, "apps", "backoffice", "Cargo.toml")
		require.NoError(t, os.MkdirAll(filepath.Dir(appManifest), 0o755))
		require.NoError(t, os.WriteFile(appManifest, []byte("[package]\nname = \"schemas-shop-api-backoffice-app\"\nversion = \"0.1.0\"\nedition = \"2021\"\n\n[dependencies]\n"), 0o644))

		report, err := checkJSON(t, servicesRoot)
		require.NoError(t, err)
		assert.True(t, report.OK)
		assert.Equal(t, 2, report.Warnings)
		require.Len(t, report.Diagnostics, 2)
		byFile := map[string]checkDiagnostic{}
		for _, d := range report.Diagnostics {
			assert.Equal(t, "shop-api", d.Service)
			assert.Equal(t, "warning", d.Severity)
			byFile[d.File] = d
		}
		assert.Contains(t, byFile[implManifest].Message, "async-trait")
		assert.Contains(t, byFile[appManifest].Message, "tokio")
		assert.Contains(t, byFile[appManifest].Message, "schemas-shop-api-api")
		assert.NoDirExists(t, filepath.Join(repoRoot, "schemas", "dist"))
	})

	t.Run("Go per-API and enclosing go.mod", func(t *testing.T) {
		repoRoot := t.TempDir()
		servicesRoot := filepath.Join(repoRoot, "schemas", "services")
		writeJSONService(t, servicesRoot, "shop-api",
			`{"name": "shop-api", "kind": "API", "outputs": {"types": {"go": {"enabled": true}}, "api": {"enabled": true, "language": "GO"}}}`,
			simpleOp)

		// An enclosing go.mod without an existing Go implementation draws no warning.
		rootMod := filepath.Join(repoRoot, "go.mod")
		rootModContent := "module example.com/myproject\n\ngo 1.27.3\n"
		require.NoError(t, os.WriteFile(rootMod, []byte(rootModContent), 0o644))
		report, err := checkJSON(t, servicesRoot)
		require.NoError(t, err)
		assert.True(t, report.OK)
		assert.Equal(t, 0, report.Warnings)

		// Once go/shop-api holds a Go file, check inspects the enclosing go.mod.
		implDir := filepath.Join(repoRoot, "go", "shop-api")
		require.NoError(t, os.MkdirAll(implDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(implDir, "implementation.go"), []byte("package shopapi\n"), 0o644))

		report, err = checkJSON(t, servicesRoot)
		require.NoError(t, err)
		assert.True(t, report.OK)
		assert.Equal(t, 1, report.Warnings)
		require.Len(t, report.Diagnostics, 1)
		assert.Equal(t, "shop-api", report.Diagnostics[0].Service)
		assert.Equal(t, "warning", report.Diagnostics[0].Severity)
		assert.Equal(t, rootMod, report.Diagnostics[0].File)
		assert.Contains(t, report.Diagnostics[0].Message, "example.com/schemas/api/shop-api => ./schemas/dist/api/shop-api")
		assert.NoDirExists(t, filepath.Join(repoRoot, "schemas", "dist"))
		assert.Equal(t, rootModContent, string(mustRead(t, rootMod)))

		// Adding a per-API go.mod checks that manifest instead.
		implMod := filepath.Join(implDir, "go.mod")
		require.NoError(t, os.WriteFile(implMod, []byte("module example.com/schemas/implementation/shop-api\n\ngo 1.27.3\n"), 0o644))
		report, err = checkJSON(t, servicesRoot)
		require.NoError(t, err)
		assert.True(t, report.OK)
		assert.Equal(t, 1, report.Warnings)
		require.Len(t, report.Diagnostics, 1)
		assert.Equal(t, implMod, report.Diagnostics[0].File)
		assert.Contains(t, report.Diagnostics[0].Message, "example.com/schemas/api/shop-api => ../../schemas/dist/api/shop-api")
	})

	t.Run("watch re-checks when a scaffold manifest is edited", func(t *testing.T) {
		repoRoot := t.TempDir()
		servicesRoot := filepath.Join(repoRoot, "schemas", "services")
		writeJSONService(t, servicesRoot, "shop-api",
			`{"name": "shop-api", "kind": "API", "outputs": {"types": {"typescript": {"enabled": true}}, "sdk": {"typescript": {"enabled": true}}}}`,
			simpleOp)
		siteDir := filepath.Join(servicesRoot, "shop-web")
		require.NoError(t, os.MkdirAll(siteDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(siteDir, "schema.config.json"),
			[]byte(`{"name": "shop-web", "kind": "Site", "calls": [{"name": "shop-api", "kind": "API"}]}`), 0o644))

		manifest := filepath.Join(repoRoot, "web", "shop-web", "package.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(manifest), 0o755))
		require.NoError(t, os.WriteFile(manifest, []byte(`{"name": "@schemas/shop-web-site", "dependencies": {}}`+"\n"), 0o644))

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		out := &lockedBuffer{}
		root := New(Config{})
		root.SetOut(out)
		root.SetErr(new(bytes.Buffer))
		root.SetArgs([]string{"check", "--watch", "--json", "--interval", "20ms", servicesRoot})
		done := make(chan error, 1)
		go func() { done <- root.ExecuteContext(ctx) }()

		next := watchReports(t, out)
		first := next()
		assert.True(t, first.OK)
		assert.Equal(t, 1, first.Warnings)

		writeByRename(t, manifest, []byte(`{"name": "@schemas/shop-web-site", "dependencies": {"@schemas/shop-api-sdk": "workspace:*"}}`+"\n"))
		updated := next()
		assert.True(t, updated.OK)
		assert.Equal(t, 0, updated.Warnings)
		assert.Equal(t, []string{"shop-web"}, updated.Checked)
		assert.Equal(t, []string{manifest}, updated.Changed)

		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Fatal("check --watch did not stop when its context ended")
		}
	})
}

// TestCheckWritesTheTablesAVersionGraphGenerates: like a build, a check of
// a DB service whose schema declares a version graph writes the
// declarations of the graph's generated tables beside its sentinel
// (src/tables.generated.ts, #1031), as the fixture commits them, and the
// API whose views name them in @source checks in the same run.
func TestCheckWritesTheTablesAVersionGraphGenerates(t *testing.T) {
	servicesRoot := prepareTSServicesRoot(t, "fixture-version-graph-db", "fixture-graph-tables-api")
	tables := filepath.Join(servicesRoot, "fixture-version-graph-db", "src", "tables.generated.ts")
	committed, err := os.ReadFile(tables)
	require.NoError(t, err)
	require.NoError(t, os.Remove(tables))

	out, err := runCheckCommand(t, servicesRoot)
	require.NoError(t, err, out)
	assert.Regexp(t, `^Checked 2 schema services in \d+ms: ok\n$`, out)
	written, err := os.ReadFile(tables)
	require.NoError(t, err, "the check wrote no tables.generated.ts")
	assert.Equal(t, string(committed), string(written))
	index, err := os.ReadFile(filepath.Join(servicesRoot, "fixture-version-graph-db", "src", "index.ts"))
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(index), `export * from "./tables.generated";`))
}

func TestCheckReportsMCPHygieneWarningsWithoutFailing(t *testing.T) {
	servicesRoot := t.TempDir()
	writeJSONService(t, servicesRoot, "shop-api",
		`{
			"name": "shop-api",
			"kind": "API",
			"outputs": {
				"types": {"go": {"enabled": true}},
				"api": {
					"enabled": true,
					"mcp": true,
					"mcpInstructions": "CRITICAL: Think step by step before answering."
				}
			}
		}`,
		`{
			"operationSets": [{
				"name": "Orders",
				"operations": [{
					"name": "getOrder",
					"httpMethod": "GET",
					"restPath": "orders/{id}",
					"typeRef": {"name": "string"},
					"required": true,
					"arguments": [{"name": "id", "typeRef": {"name": "string"}, "required": true}],
					"docs": {
						"title": "Get order",
						"description": "IMPORTANT: YOU MUST check permissions.",
						"capability": "orders.get",
						"lifecycle": "active",
						"visibility": "public",
						"mappingStatus": "mapped",
						"replayMode": "read_only"
					},
					"mcp": {
						"handle": "get_order",
						"hidden": false,
						"invocationPolicy": "ask"
					}
				}]
			}]
		}`)

	report, err := checkJSON(t, servicesRoot)
	require.NoError(t, err, "diagnostics: %+v", report.Diagnostics)
	assert.True(t, report.OK)
	assert.Equal(t, 0, report.Errors)
	assert.Equal(t, 4, report.Warnings)
	var msgs []string
	for _, d := range report.Diagnostics {
		assert.Equal(t, "warning", d.Severity)
		assert.Equal(t, "shop-api", d.Service)
		msgs = append(msgs, d.Message)
	}
	joined := strings.Join(msgs, "\n")
	assert.Contains(t, joined, "replayMode read_only")
	assert.Contains(t, joined, "Orders.getOrder (@docs.description): prompt booster emphasis")
	assert.Contains(t, joined, "shop-api (outputs.api.mcpInstructions): prompt booster emphasis")
	assert.Contains(t, joined, "shop-api (outputs.api.mcpInstructions): legacy reasoning or verification scaffold")
}
