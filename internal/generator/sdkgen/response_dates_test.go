package sdkgen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sdkgen/sdktest"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// loadResponseDatesAPI loads response-dates-api and response-dates-lib
// (sdktest.LoadResponseDatesService), and generates the API's output and
// its types' parseable names, the library's Stamp and Mark among them.
func loadResponseDatesAPI(t *testing.T) (api, library *ir.Schema, apiOutput *apigen.APIOutput, parseable map[string]bool) {
	t.Helper()
	api, library, err := sdktest.LoadResponseDatesService()
	if err != nil {
		t.Fatalf("load %s: %v", sdktest.ResponseDatesService, err)
	}
	deps := map[string]*ir.Schema{sdktest.ResponseDatesLibrary: library}
	apiOutput, err = apigen.Generate(api, apigen.Options{
		Provider:     sessionauth.Provider{},
		SchemaName:   sdktest.ResponseDatesService,
		Dependencies: deps,
		Clock:        nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	tsOutput, err := tsgen.Generate(api, responseDatesTypesOptions(sdktest.ResponseDatesService, deps))
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}
	return api, library, apiOutput, tsgen.ParseableTypeNames(tsOutput)
}

// responseDatesTypesOptions are the tsgen options of the types package of
// the schema name, which depends on deps' packages by their default names.
func responseDatesTypesOptions(name string, deps map[string]*ir.Schema) tsgen.Options {
	packages := map[string]string{}
	for dep := range deps {
		packages[dep] = naming.Default().NpmTypesPackage(dep)
	}
	return tsgen.Options{SchemaName: name, Dependencies: deps, DependencyPackages: packages, Clock: nestedArraysClock}
}

// generatedNamespace generates the TypeScript SDK of apiOutput into a
// temporary directory and returns its namespaces/<file>.
func generatedNamespace(t *testing.T, apiOutput *apigen.APIOutput, parseable map[string]bool, file string) string {
	t.Helper()
	dir := t.TempDir()
	writePagedSDK(t, apiOutput, parseable, dir)
	data, err := os.ReadFile(filepath.Join(dir, "namespaces", file))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// methodBody returns the method name of a generated namespace file, from
// its signature to the line that closes it.
func methodBody(t *testing.T, source, name string) string {
	t.Helper()
	match := regexp.MustCompile(`(?s)\n  public (?:async \*?)?` + regexp.QuoteMeta(name) + `\(.*?\n  \}\n`).FindString(source)
	if match == "" {
		t.Fatalf("no method %s in:\n%s", name, source)
	}
	return match
}

// decodeCase is a method of a generated namespace file and the statement
// that answers its response.
type decodeCase struct {
	file, method, want string
}

// checkDecodes checks that each case's method answers with its want.
func checkDecodes(t *testing.T, apiOutput *apigen.APIOutput, parseable map[string]bool, cases []decodeCase) {
	t.Helper()
	sources := map[string]string{}
	for _, c := range cases {
		if _, ok := sources[c.file]; !ok {
			sources[c.file] = generatedNamespace(t, apiOutput, parseable, c.file)
		}
		if body := methodBody(t, sources[c.file], c.method); !strings.Contains(body, c.want) {
			t.Errorf("%s %s does not answer with %q:\n%s", c.file, c.method, c.want, body)
		}
	}
}

// TestSDKMethodsDecodeEveryResponseShape: every method whose response type
// has a parse<Type>FromJSON answers with it, whatever the response's shape
// and whichever schema declares the type. In response-dates-api that is one
// value, a list, a list of lists, a page, a map, a map of lists, one value
// that may be null and a union, from a GET, a POST, a PUT, a PATCH and a
// DELETE, of the API's Event and Entry and of response-dates-lib's Stamp
// and Mark; a number is answered as it is. A table a database schema
// declares, read by an API (fixture-workflow-api's getOrder,
// fixture-approvals-api's reassignTask), and a behavior operation's result
// decode alike, a subscription decodes each result it yields, and an
// @httpBinaryStream body is answered unread.
func TestSDKMethodsDecodeEveryResponseShape(t *testing.T) {
	_, _, apiOutput, parseable := loadResponseDatesAPI(t)
	checkDecodes(t, apiOutput, parseable, []decodeCase{
		{"event.ts", "getEvent", "return parseEventFromJSON(result);"},
		{"event.ts", "listEvents", "return Array.isArray(result) ? result.map(parseEventFromJSON) : result;"},
		{"event.ts", "eventRows", "row.map(parseEventFromJSON)"},
		{"event.ts", "pageEvents", "items: Array.isArray(result.items) ? result.items.map(parseEventFromJSON) : result.items,"},
		{"event.ts", "eventsByName", "[key, parseEventFromJSON(value)]"},
		{"event.ts", "eventGroups", "value.map(parseEventFromJSON)"},
		{"event.ts", "findEvent", "return result === null ? null : parseEventFromJSON(result);"},
		{"event.ts", "getEntry", "return parseEntryFromJSON(result);"},
		{"event.ts", "listEntries", "result.map(parseEntryFromJSON)"},
		{"event.ts", "countEvents", "return result;"},
		{"stamp.ts", "getStamp", "return parseStampFromJSON(result);"},
		{"stamp.ts", "listStamps", "return Array.isArray(result) ? result.map(parseStampFromJSON) : result;"},
		{"stamp.ts", "pageStamps", "items: Array.isArray(result.items) ? result.items.map(parseStampFromJSON) : result.items,"},
		{"stamp.ts", "stampsByLabel", "[key, parseStampFromJSON(value)]"},
		{"stamp.ts", "findStamp", "return result === null ? null : parseStampFromJSON(result);"},
		{"stamp.ts", "getMark", "return parseMarkFromJSON(result);"},
		{"stamp.ts", "stamp", "return parseStampFromJSON(result);"},
		{"stamp.ts", "relabelStamp", "return parseStampFromJSON(result);"},
		{"stamp.ts", "restamp", "return parseStampFromJSON(result);"},
		{"stamp.ts", "removeStamp", "return parseStampFromJSON(result);"},
	})

	_, _, workflow, workflowParseable := loadWorkflowAPI(t)
	checkDecodes(t, workflow, workflowParseable, []decodeCase{
		{"order.ts", "getOrder", "return parseOrderFromJSON(result);"},
		{"order.ts", "transition", "return parseOrderStatusTransitionResultFromJSON(result);"},
	})
	_, _, approvals, approvalsParseable := loadBehaviorAPI(t, approvalsAPI, "fixture-approvals-db")
	checkDecodes(t, approvals, approvalsParseable, []decodeCase{
		{"task-admin.ts", "reassignTask", "return parseTaskFromJSON(result);"},
	})

	subscribable := subscribableSDKSchema()
	subscribableOutput, err := apigen.Generate(subscribable, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: subscribable.Name, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	subscribableTypes, err := tsgen.Generate(subscribable, tsgen.Options{SchemaName: subscribable.Name, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}
	checkDecodes(t, subscribableOutput, tsgen.ParseableTypeNames(subscribableTypes), []decodeCase{
		{"orders.ts", "subscribeGetOrder", "return parseOrderViewFromJSON(result);"},
		{"orders.ts", "subscribeListOrders", "result.map(parseOrderViewFromJSON)"},
	})

	stream, err := loader.LoadService(filepath.Join(fixturesDir, streamService))
	if err != nil {
		t.Fatalf("load %s: %v", streamService, err)
	}
	streamOutput, err := apigen.Generate(stream, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: streamService, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	streamTypes, err := tsgen.Generate(stream, tsgen.Options{SchemaName: streamService, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}
	checkDecodes(t, streamOutput, tsgen.ParseableTypeNames(streamTypes), []decodeCase{
		{"reports.ts", "exportReport", "return result;"},
	})
}

// TestImportedTypesAreParseable: the parseable names of a types package
// hold the object types and unions it imports, whose parse<Type>FromJSON
// its index.ts re-exports from the dependency's package.
func TestImportedTypesAreParseable(t *testing.T) {
	api, library, _, parseable := loadResponseDatesAPI(t)
	for _, name := range []string{"Event", "Reminder", "Entry", "Stamp", "Mark"} {
		if !parseable[name] {
			t.Errorf("%s is not parseable", name)
		}
	}
	deps := map[string]*ir.Schema{sdktest.ResponseDatesLibrary: library}
	tsOutput, err := tsgen.Generate(api, responseDatesTypesOptions(sdktest.ResponseDatesService, deps))
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}
	dir := t.TempDir()
	if err := tsgen.WriteTypes(tsOutput, dir); err != nil {
		t.Fatalf("write types: %v", err)
	}
	index, err := os.ReadFile(filepath.Join(dir, "index.ts"))
	if err != nil {
		t.Fatal(err)
	}
	lib := naming.Default().NpmTypesPackage(sdktest.ResponseDatesLibrary)
	for _, want := range []string{
		"  parseStampFromJSON,\n  applyStampDefaults,\n  normalizeStampScalars,\n} from '" + lib + "/validators/types';",
		"export { parseMarkFromJSON } from '" + lib + "/validators';",
	} {
		if !strings.Contains(string(index), want) {
			t.Errorf("index.ts does not hold %q:\n%s", want, index)
		}
	}
}

// TestResponseDatesSDKRuns type-checks the TypeScript SDK of
// response-dates-api against its types package, which depends on
// response-dates-lib's, then runs test_response_dates.js: a single read, a
// list, a list of lists, a page, a map, a map of lists, a read that may be
// null, a union, an imported type's read, list, page, map and null, an
// imported union and an imported type's POST, PUT, PATCH and DELETE each
// reach the caller with their date-time fields as Date values. It runs
// twice: as the core writes the SDK, whose methods answer with the objects
// parse<Type>FromJSON builds, and with typescript.sdk_decode_in_place =
// "on", whose methods answer with the objects the response interceptor saw.
func TestResponseDatesSDKRuns(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		requireOrSkipTSTooling(t, fmt.Sprintf("bun not available: %v", err))
	}
	paths := testpaths.Local(t)
	tempRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}

	api, library, apiOutput, parseable := loadResponseDatesAPI(t)
	// The library's types package first: the API's compiled dist needs it.
	var apiTypesDir string
	for _, pkg := range []goldenTypes{
		{name: sdktest.ResponseDatesLibrary, schema: library},
		{name: sdktest.ResponseDatesService, schema: api, deps: map[string]*ir.Schema{sdktest.ResponseDatesLibrary: library}},
	} {
		tsOutput, err := tsgen.Generate(pkg.schema, responseDatesTypesOptions(pkg.name, pkg.deps))
		if err != nil {
			t.Fatalf("tsgen.Generate %s: %v", pkg.name, err)
		}
		typesDir := filepath.Join(tempRoot, "types", "typescript", pkg.name)
		if err := tsgen.SetScalarLibSpec(tsOutput, paths, typesDir); err != nil {
			t.Fatalf("set superscalar spec for %s: %v", pkg.name, err)
		}
		if err := tsgen.WriteTypes(tsOutput, typesDir); err != nil {
			t.Fatalf("write types %s: %v", pkg.name, err)
		}
		if err := (tsgen.WorkspaceRoot{OutputRoot: tempRoot, Paths: paths}).Write(); err != nil {
			t.Fatalf("write workspace root: %v", err)
		}
		install := exec.Command(bunPath, "install")
		install.Dir = typesDir
		if out, err := install.CombinedOutput(); err != nil {
			requireOrSkipTSTooling(t, fmt.Sprintf("bun install failed for types %s (likely offline): %v\n%s", pkg.name, err, out))
		}
		build := exec.Command(bunPath, "x", "tsc")
		build.Dir = typesDir
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("types package %s does not type-check: %v\n%s", pkg.name, err, out)
		}
		apiTypesDir = typesDir
	}

	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve current test file path")
	}
	for _, inPlace := range []bool{false, true} {
		name, decodeInPlace := "copy", "0"
		n := naming.Default()
		if inPlace {
			name, decodeInPlace = "in_place", "1"
			n.TypeScript.SDKDecodeInPlace = naming.TypeScriptOn
		}
		t.Run(name, func(t *testing.T) {
			apiOutput.Naming = n
			sdkDir := filepath.Join(tempRoot, "sdk", "typescript", name, sdktest.ResponseDatesService)
			writePagedSDK(t, apiOutput, parseable, sdkDir)
			if err := CompileSDK(sdkDir, apiTypesDir); err != nil {
				t.Fatalf("generated SDK does not type-check: %v", err)
			}
			run := exec.Command(bunPath, "test", filepath.Join(filepath.Dir(currentFile), "test_response_dates.js"))
			run.Env = append(os.Environ(), "SDK_DIR="+sdkDir, "DECODE_IN_PLACE="+decodeInPlace)
			if out, err := run.CombinedOutput(); err != nil {
				t.Fatalf("test_response_dates.js failed: %v\n%s", err, out)
			}
		})
	}
}

// TestSDKDecodeInPlace: with typescript.sdk_decode_in_place = "on" every
// method whose response type has a parse<Type>FromJSON answers through
// client.ts's in-place decoders, whatever the response's shape, and imports
// only the ones it uses; without the key client.ts has none of them.
func TestSDKDecodeInPlace(t *testing.T) {
	_, _, apiOutput, parseable := loadResponseDatesAPI(t)
	core := t.TempDir()
	writePagedSDK(t, apiOutput, parseable, core)
	client, err := os.ReadFile(filepath.Join(core, "client.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(client), "decodePayload") {
		t.Errorf("client.ts without the key holds decodePayload:\n%s", client)
	}

	n := naming.Default()
	n.TypeScript.SDKDecodeInPlace = naming.TypeScriptOn
	apiOutput.Naming = n
	keyed := t.TempDir()
	writePagedSDK(t, apiOutput, parseable, keyed)
	client, err = os.ReadFile(filepath.Join(keyed, "client.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, helper := range []string{"decodePayload", "decodePayloads", "decodePayloadRows", "decodePayloadMap"} {
		if !strings.Contains(string(client), "export function "+helper+"<P>(") {
			t.Errorf("client.ts does not export %s", helper)
		}
	}
	checkDecodes(t, apiOutput, parseable, []decodeCase{
		{"event.ts", "getEvent", "return decodePayload(result, parseEventFromJSON);"},
		{"event.ts", "listEvents", "return decodePayloads(result, parseEventFromJSON);"},
		{"event.ts", "eventRows", "return decodePayloadRows(result, parseEventFromJSON);"},
		{"event.ts", "pageEvents", "return { items: decodePayloads(result.items, parseEventFromJSON), next: result.next };"},
		{"event.ts", "eventsByName", "return decodePayloadMap(result, parseEventFromJSON, false);"},
		{"event.ts", "eventGroups", "return decodePayloadMap(result, parseEventFromJSON, true);"},
		{"event.ts", "findEvent", "return result === null ? null : decodePayload(result, parseEventFromJSON);"},
		{"event.ts", "countEvents", "return result;"},
		{"stamp.ts", "getStamp", "return decodePayload(result, parseStampFromJSON);"},
		{"stamp.ts", "removeStamp", "return decodePayload(result, parseStampFromJSON);"},
	})
	stamp := generatedNamespace(t, apiOutput, parseable, "stamp.ts")
	const stampImport = "import { decodePayload, decodePayloadMap, decodePayloads, HttpClient, "
	if !strings.Contains(stamp, stampImport) {
		t.Errorf("stamp.ts does not import %q:\n%s", stampImport, stamp)
	}
}
