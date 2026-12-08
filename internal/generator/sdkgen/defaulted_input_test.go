package sdkgen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/sdkgen/sdktest"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
)

// defaultedInputCheck is the file tsc checks the SDK of defaulted-input-api
// with: a call may leave out a field of its input the schema gives a
// default, and state it, and may not leave out a field it gives none. tsc
// fails on a @ts-expect-error line it accepts.
const defaultedInputCheck = `import { DefaultedInputApiSDK } from './index';

declare const sdk: DefaultedInputApiSDK;

// tags, pinned, stage and extras have a default.
void sdk.note.createNote({ title: 'a', style: { size: 1, color: 'plain' } });
void sdk.note.createNote({
  title: 'a',
  tags: ['x'],
  pinned: true,
  stage: 'live',
  extras: { a: 1 },
  style: { size: 1, color: 'red' },
});
// @ts-expect-error title has no default
void sdk.note.createNote({ tags: [], style: { size: 1, color: 'plain' } });
// @ts-expect-error a field with a default still holds its type
void sdk.note.createNote({ title: 'a', tags: 'x', style: { size: 1, color: 'plain' } });
`

// loadDefaultedInputAPI is defaulted-input-api's schema, API output and
// parseable types.
func loadDefaultedInputAPI(t *testing.T) (*apigen.APIOutput, map[string]bool) {
	t.Helper()
	schema, err := sdktest.LoadDefaultedInputService()
	if err != nil {
		t.Fatalf("load %s: %v", sdktest.DefaultedInputService, err)
	}
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:   sessionauth.Provider{},
		SchemaName: sdktest.DefaultedInputService,
		Clock:      nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	tsOutput, err := tsgen.Generate(schema, tsgen.Options{SchemaName: sdktest.DefaultedInputService, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}
	return apiOutput, tsgen.ParseableTypeNames(tsOutput)
}

// TestDefaultedInputFieldsAreOptionalInTheSDK pins what the SDK of
// defaulted-input-api writes for an input that declares defaults (#1055):
// the method takes its input with each required field the schema gives a
// default optional, and checks it with the defaults filled in, as the
// server reads it. An input that only holds a value with a default keeps
// its type and is checked the same way.
func TestDefaultedInputFieldsAreOptionalInTheSDK(t *testing.T) {
	apiOutput, parseable := loadDefaultedInputAPI(t)
	for _, endpoint := range apiOutput.Endpoints {
		var want []string
		if endpoint.Name == "createNote" {
			want = []string{"tags", "pinned", "stage", "extras"}
		}
		if strings.Join(endpoint.InputDefaults, ",") != strings.Join(want, ",") || !endpoint.InputFillsDefaults {
			t.Errorf("%s: input defaults %v, fills %v; want %v, true", endpoint.Name, endpoint.InputDefaults, endpoint.InputFillsDefaults, want)
		}
	}

	dir := t.TempDir()
	writePagedSDK(t, apiOutput, parseable, dir)
	source, err := os.ReadFile(filepath.Join(dir, "namespaces", "note.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"    input: Omit<NewNote, 'tags' | 'pinned' | 'stage' | 'extras'> & Partial<Pick<NewNote, 'tags' | 'pinned' | 'stage' | 'extras'>>,\n",
		"validateNewNote(applyNewNoteDefaults(input) as NewNote);",
		"    input: Restyle,\n",
		"validateRestyle(applyRestyleDefaults(input) as Restyle);",
	} {
		if !strings.Contains(string(source), want) {
			t.Errorf("namespaces/note.ts lacks %q:\n%s", want, source)
		}
	}
}

// TestDefaultedInputSDKCompilesAndRuns type-checks the TypeScript SDK of
// defaulted-input-api against its generated types package, with
// defaultedInputCheck beside it, then runs test_defaulted_input.js: a call
// that leaves out the fields the schema gives a default passes the SDK's
// check and is sent as the caller wrote it, for the server to fill; one
// that leaves out a field with no default, or states a defaulted one
// wrongly, fails the check before any request.
func TestDefaultedInputSDKCompilesAndRuns(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		requireOrSkipTSTooling(t, fmt.Sprintf("bun not available: %v", err))
	}
	tempRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	schema, err := sdktest.LoadDefaultedInputService()
	if err != nil {
		t.Fatalf("load %s: %v", sdktest.DefaultedInputService, err)
	}
	apiOutput, parseable := loadDefaultedInputAPI(t)
	typesDir := writeTypesPackage(t, bunPath, schema, sdktest.DefaultedInputService, tempRoot)
	for _, lazy := range []bool{false, true} {
		name := "typescript"
		if lazy {
			name = "typescript-lazy"
		}
		sdkOutput, err := Generate(apiOutput, parseable, nestedArraysClock)
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		// The SDK that loads its validators on its first call (D82) fills
		// the defaults with the function it loads beside them.
		sdkOutput.LazyValidation = lazy
		sdkDir := filepath.Join(tempRoot, "sdk", name, sdktest.DefaultedInputService)
		if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, nestedArraysClock); err != nil {
			t.Fatalf("WriteSDKWithTools: %v", err)
		}
		if err := os.WriteFile(filepath.Join(sdkDir, "defaulted_input.check.ts"), []byte(defaultedInputCheck), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := CompileSDK(sdkDir, typesDir); err != nil {
			t.Fatalf("generated SDK (%s) does not type-check: %v", name, err)
		}

		_, currentFile, _, ok := runtime.Caller(0)
		if !ok {
			t.Fatal("resolve current test file path")
		}
		run := exec.Command(bunPath, "test", filepath.Join(filepath.Dir(currentFile), "test_defaulted_input.js"))
		run.Env = append(os.Environ(), "SDK_DIR="+sdkDir)
		if out, err := run.CombinedOutput(); err != nil {
			t.Fatalf("defaulted input SDK (%s) runtime test failed: %v\n%s", name, err, out)
		}
	}
}
