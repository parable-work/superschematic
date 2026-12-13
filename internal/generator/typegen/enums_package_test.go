package typegen

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/goldentest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// enumsPackageOn is a naming file that sets go.enums_package = "on".
var enumsPackageOn = naming.Naming{Go: naming.GoConfig{EnumsPackage: naming.GoOn}}

// enumsPackageModules generates the Go types of the state machine fixtures:
// fixture-state-machine-enums, which declares one enum and nothing else, and
// fixture-state-machine-db, which declares four enums, imports the first
// module's, and holds them in a table, a JSON field and four state machines.
func enumsPackageModules(t *testing.T, n naming.Naming) (enums, db *ModuleOutput) {
	t.Helper()
	enumsSchema, _ := loadFixture(t, stateMachineEnumService)
	dbSchema, _ := loadFixture(t, stateMachineService)
	clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	module := func(name string) string { return "example.com/schemas/types/go/" + name }
	enums, err := Generate(enumsSchema, Options{SchemaName: stateMachineEnumService, ModulePath: module(stateMachineEnumService), Naming: n, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	db, err = Generate(dbSchema, Options{
		SchemaName:        stateMachineService,
		ModulePath:        module(stateMachineService),
		Dependencies:      map[string]*ir.Schema{stateMachineEnumService: enumsSchema},
		DependencyModules: map[string]string{stateMachineEnumService: module(stateMachineEnumService)},
		Naming:            n,
		Clock:             clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	return enums, db
}

// goFile is what a test reads of one generated Go file.
type goFile struct {
	source  string
	pkg     string
	imports []string
	// types maps each declared type to whether it is an alias.
	types map[string]bool
	// methods lists the methods of each receiver type, sorted.
	methods map[string][]string
	// funcs are the file's functions that are not methods.
	funcs []string
}

func parseGoFile(t *testing.T, path string) goFile {
	t.Helper()
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parser.ParseFile(token.NewFileSet(), path, source, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("%s does not parse: %v", path, err)
	}
	file := goFile{source: string(source), pkg: parsed.Name.Name, types: map[string]bool{}, methods: map[string][]string{}}
	for _, spec := range parsed.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			t.Fatal(err)
		}
		file.imports = append(file.imports, importPath)
	}
	sort.Strings(file.imports)
	for _, decl := range parsed.Decls {
		switch decl := decl.(type) {
		case *ast.GenDecl:
			for _, spec := range decl.Specs {
				if typeSpec, ok := spec.(*ast.TypeSpec); ok {
					file.types[typeSpec.Name.Name] = typeSpec.Assign.IsValid()
				}
			}
		case *ast.FuncDecl:
			if decl.Recv == nil {
				file.funcs = append(file.funcs, decl.Name.Name)
				continue
			}
			receiver := decl.Recv.List[0].Type
			if star, ok := receiver.(*ast.StarExpr); ok {
				receiver = star.X
			}
			name := receiver.(*ast.Ident).Name
			file.methods[name] = append(file.methods[name], decl.Name.Name)
		}
	}
	for name := range file.methods {
		sort.Strings(file.methods[name])
	}
	return file
}

// TestEnumsPackageIsOffByDefault: without go.enums_package a module has no
// enums directory, and enums.go declares the schema's enums in full.
func TestEnumsPackageIsOffByDefault(t *testing.T) {
	_, db := enumsPackageModules(t, naming.Naming{})
	if db.WritesEnumsPackage() {
		t.Fatal("WritesEnumsPackage() is true with the key off")
	}
	dir := t.TempDir()
	if err := WriteTypes(db, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, EnumsPackageDir)); !os.IsNotExist(err) {
		t.Fatalf("the module has an %s directory with the key off: %v", EnumsPackageDir, err)
	}
	file := parseGoFile(t, filepath.Join(dir, "enums.go"))
	if alias, declared := file.types["TicketState"]; !declared || alias {
		t.Errorf("enums.go does not declare TicketState in full: declared %t, alias %t", declared, alias)
	}
	if len(file.methods["TicketState"]) == 0 {
		t.Error("enums.go declares no method of TicketState")
	}
}

// TestWriteTypesGoldenWithEnumsPackage writes two modules with
// go.enums_package = "on": a module of one enum and no scalars.go, and a
// module with enums of its own, an enum of the first, and types. The key
// changes enums.go and README.md and adds enums/enums.go, which are
// compared against their golden copies. Every other file is the one the
// key off writes, the golden copy of TestWriteTypesGolden. Regenerate with:
// go test ./internal/generator/typegen -run TestWriteTypesGoldenWithEnumsPackage -update
func TestWriteTypesGoldenWithEnumsPackage(t *testing.T) {
	enums, db := enumsPackageModules(t, enumsPackageOn)
	changed := []string{"README.md", "enums.go", "enums/enums.go"}
	for name, output := range map[string]*ModuleOutput{stateMachineEnumService: enums, stateMachineService: db} {
		t.Run(name, func(t *testing.T) {
			tempRoot := t.TempDir()
			outDir := filepath.Join(tempRoot, name)
			paths := naming.LocalPaths{ScalarGo: filepath.Join(tempRoot, "scalars", "go"), SchemaIR: filepath.Join(tempRoot, "ir")}
			if err := SetReplacePaths(output, paths, outDir); err != nil {
				t.Fatal(err)
			}
			if err := WriteTypes(output, outDir); err != nil {
				t.Fatal(err)
			}
			keyOff := filepath.Join("testdata", "golden", name)
			var unchanged []string
			for _, rel := range goldentest.ListFiles(t, outDir) {
				if slices.Contains(changed, rel) {
					continue
				}
				unchanged = append(unchanged, rel)
				got, err := os.ReadFile(filepath.Join(outDir, rel))
				if err != nil {
					t.Fatal(err)
				}
				want, err := os.ReadFile(filepath.Join(keyOff, rel))
				if err != nil {
					t.Fatalf("%s is not a file the key off writes: %v", rel, err)
				}
				if string(got) != string(want) {
					t.Errorf("%s differs from the file the key off writes, %s", rel, filepath.Join(keyOff, rel))
				}
				if err := os.Remove(filepath.Join(outDir, rel)); err != nil {
					t.Fatal(err)
				}
			}
			for _, rel := range goldentest.ListFiles(t, keyOff) {
				if !slices.Contains(changed, rel) && !slices.Contains(unchanged, rel) {
					t.Errorf("the key on does not write %s, which the key off writes", rel)
				}
			}
			goldentest.Tree(t, outDir, filepath.Join("testdata", "golden", "enums-package", name))
		})
	}
}

// enumMethods are the methods every generated enum has.
var enumMethods = []string{"IsValid", "String", "UnmarshalJSON", "Validate", "ValidateRequired", "Values"}

// TestEnumsPackageHoldsTheEnums: with go.enums_package = "on" the enums
// package declares each of the schema's own enums in full and imports the
// standard library and the scalar library's validation package, nothing
// else: neither the scalar binding nor the types package nor a dependency.
// enums.go of the types package declares each enum and each member as an
// alias, of the enums package's for an enum of the schema and of the
// dependency's types package for an imported one, and declares no function.
func TestEnumsPackageHoldsTheEnums(t *testing.T) {
	enums, db := enumsPackageModules(t, enumsPackageOn)
	scalar := naming.Default().ScalarGoModule
	stdlib := []string{"bytes", "encoding/json", "errors", "reflect", "strconv"}
	root := t.TempDir()
	dirs := map[*ModuleOutput]string{enums: filepath.Join(root, "enums-module"), db: filepath.Join(root, "db-module")}
	for output, dir := range dirs {
		if !output.WritesEnumsPackage() {
			t.Fatalf("%s: WritesEnumsPackage() is false with the key on", output.SchemaName)
		}
		if err := WriteTypes(output, dir); err != nil {
			t.Fatal(err)
		}
	}

	own := []string{"Escalation", "ReviewOutcome", "SignOffStep", "TicketState"}
	pkg := parseGoFile(t, filepath.Join(dirs[db], "enums", "enums.go"))
	if pkg.pkg != "enums" {
		t.Errorf("the enums package is named %q", pkg.pkg)
	}
	if want := slices.Sorted(slices.Values(append(stdlib, scalar+"/validation"))); !slices.Equal(pkg.imports, want) {
		t.Errorf("the enums package imports %v, want %v", pkg.imports, want)
	}
	for _, name := range own {
		if alias, declared := pkg.types[name]; !declared || alias {
			t.Errorf("the enums package does not declare %s in full: declared %t, alias %t", name, declared, alias)
		}
		if !slices.Equal(pkg.methods[name], enumMethods) {
			t.Errorf("the enums package gives %s the methods %v, want %v", name, pkg.methods[name], enumMethods)
		}
	}
	if _, declared := pkg.types["AccountStatus"]; declared {
		t.Error("the enums package declares AccountStatus, an enum of a dependency")
	}
	for _, want := range []string{
		"// Package enums holds the enums of the fixture-state-machine-db schema.",
		"type ValidationError = validation.ValidationError",
		`TicketState_InProgress TicketState = "in_progress"`,
	} {
		if !strings.Contains(pkg.source, want) {
			t.Errorf("the enums package lacks %q", want)
		}
	}

	types := parseGoFile(t, filepath.Join(dirs[db], "enums.go"))
	wantImports := slices.Sorted(slices.Values([]string{db.ModulePath + "/enums", enums.ModulePath}))
	if types.pkg != "types" || !slices.Equal(types.imports, wantImports) {
		t.Errorf("enums.go is package %s and imports %v, want types and %v", types.pkg, types.imports, wantImports)
	}
	if len(types.funcs) > 0 || len(types.methods) > 0 {
		t.Errorf("enums.go declares functions %v and methods %v beside the aliases", types.funcs, types.methods)
	}
	for _, name := range append(slices.Clone(own), "AccountStatus") {
		if alias, declared := types.types[name]; !declared || !alias {
			t.Errorf("enums.go does not declare %s as an alias: declared %t, alias %t", name, declared, alias)
		}
	}
	for _, want := range []string{
		"type TicketState = localenums.TicketState",
		"TicketState_InProgress TicketState = localenums.TicketState_InProgress",
		"type AccountStatus = fixturestatemachineenums.AccountStatus",
		"AccountStatus_Closed AccountStatus = fixturestatemachineenums.AccountStatus_Closed",
	} {
		if !strings.Contains(types.source, want) {
			t.Errorf("enums.go lacks %q", want)
		}
	}
	// scalars.go of this module declares ValidationError.
	if _, declared := types.types["ValidationError"]; declared {
		t.Error("enums.go declares ValidationError beside scalars.go")
	}

	// A module with no scalars.go: its enums.go takes ValidationError from
	// the validation package too, so the types package imports no cgo
	// package for its enums either.
	if enums.WritesScalars() {
		t.Fatalf("%s has a scalars.go", enums.SchemaName)
	}
	enumOnly := parseGoFile(t, filepath.Join(dirs[enums], "enums.go"))
	if want := slices.Sorted(slices.Values([]string{enums.ModulePath + "/enums", scalar + "/validation"})); !slices.Equal(enumOnly.imports, want) {
		t.Errorf("enums.go of a module with no scalars.go imports %v, want %v", enumOnly.imports, want)
	}
	if !strings.Contains(enumOnly.source, "type ValidationError = validation.ValidationError") {
		t.Error("enums.go of a module with no scalars.go does not alias the validation package's ValidationError")
	}

	for output, wantRows := range map[*ModuleOutput][]string{
		db: {
			"| `enums.go` | Aliases of the enums: a dependency's, and the schema's own in `enums/enums.go` |",
			"| `enums/enums.go` | The schema's own enum types with validation, in a package with no cgo |",
		},
	} {
		readme, err := os.ReadFile(filepath.Join(dirs[output], "README.md"))
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range wantRows {
			if !strings.Contains(string(readme), row) {
				t.Errorf("%s: README.md lacks the row %q", output.SchemaName, row)
			}
		}
		if strings.Contains(string(readme), "| `enums.go` | Enum types with validation |") {
			t.Errorf("%s: README.md keeps the row of an enums.go that declares the enums", output.SchemaName)
		}
	}
}

// TestEnumsPackageImportsTheNamedScalarLibrary: the validation package is
// the one of the scalar library the naming file names.
func TestEnumsPackageImportsTheNamedScalarLibrary(t *testing.T) {
	n := enumsPackageOn
	n.ScalarGoModule = "example.com/scalars"
	enums, db := enumsPackageModules(t, n)
	for _, output := range []*ModuleOutput{enums, db} {
		dir := t.TempDir()
		if err := WriteTypes(output, dir); err != nil {
			t.Fatal(err)
		}
		pkg := parseGoFile(t, filepath.Join(dir, "enums", "enums.go"))
		if !slices.Contains(pkg.imports, "example.com/scalars/validation") || strings.Contains(pkg.source, naming.Default().ScalarGoModule) {
			t.Errorf("%s: the enums package imports %v, want example.com/scalars/validation and no default module", output.SchemaName, pkg.imports)
		}
	}
}

// TestEnumsPackageComposesWithEnumTextMethods: with go.enums_package and
// go.enum_text_methods both "on", Title() and Action() are methods of the
// enum in the enums package, where the type is declared, and enums.go of
// the types package still declares no method. One key alone changes only
// its own part.
func TestEnumsPackageComposesWithEnumTextMethods(t *testing.T) {
	both := naming.Naming{Go: naming.GoConfig{EnumsPackage: naming.GoOn, EnumTextMethods: naming.GoOn}}
	textMethods := append(slices.Clone(enumMethods), "Action", "Title")
	sort.Strings(textMethods)
	for _, tc := range []struct {
		name          string
		naming        naming.Naming
		uploadProblem []string
	}{
		{"both keys", both, textMethods},
		{"the enums package alone", enumsPackageOn, enumMethods},
	} {
		dir := t.TempDir()
		if err := WriteTypes(enumTextOutput(t, tc.naming), dir); err != nil {
			t.Fatal(err)
		}
		pkg := parseGoFile(t, filepath.Join(dir, "enums", "enums.go"))
		if !slices.Equal(pkg.methods["UploadProblem"], tc.uploadProblem) {
			t.Errorf("%s: UploadProblem has the methods %v, want %v", tc.name, pkg.methods["UploadProblem"], tc.uploadProblem)
		}
		// Shade's comments carry no title: or action: line.
		if !slices.Equal(pkg.methods["Shade"], enumMethods) {
			t.Errorf("%s: Shade has the methods %v, want %v", tc.name, pkg.methods["Shade"], enumMethods)
		}
		types := parseGoFile(t, filepath.Join(dir, "enums.go"))
		if len(types.methods) > 0 || !strings.Contains(types.source, "type UploadProblem = localenums.UploadProblem") {
			t.Errorf("%s: enums.go declares the methods %v, or no alias of UploadProblem", tc.name, types.methods)
		}
		// Both files keep the member's comment, with its lines.
		for file, source := range map[string]string{"enums/enums.go": pkg.source, "enums.go": types.source} {
			if !strings.Contains(source, "UploadProblemTOO_LARGE - title: The upload was refused") {
				t.Errorf("%s: %s lost the title: line of the member's comment", tc.name, file)
			}
		}
	}
}

// TestEnumsPackageGoesWithTheKeyAndTheEnums: a module written with the key
// on and then with it off loses the enums package and its directory, and
// enums.go declares the enums in full again. A directory that holds another
// file stays, without enums.go. A schema with no enum of its own gets no
// enums package under either value.
func TestEnumsPackageGoesWithTheKeyAndTheEnums(t *testing.T) {
	_, on := enumsPackageModules(t, enumsPackageOn)
	_, off := enumsPackageModules(t, naming.Naming{})
	dir := t.TempDir()
	if err := WriteTypes(on, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "enums", "enums.go")); err != nil {
		t.Fatalf("the key on writes no enums package: %v", err)
	}
	if err := WriteTypes(off, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "enums")); !os.IsNotExist(err) {
		t.Errorf("the enums directory outlives the key: %v", err)
	}
	if file := parseGoFile(t, filepath.Join(dir, "enums.go")); file.types["TicketState"] || len(file.methods["TicketState"]) == 0 {
		t.Error("enums.go does not declare TicketState in full after the key went off")
	}

	if err := WriteTypes(on, dir); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(dir, "enums", "notes.txt")
	if err := os.WriteFile(kept, []byte("kept"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteTypes(off, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("a file beside the enums package went with it: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "enums", "enums.go")); !os.IsNotExist(err) {
		t.Errorf("enums/enums.go outlives the key: %v", err)
	}

	noEnums := ir.NewSchema("no-enums", ir.SchemaKindGeneral)
	noEnums.Types["Note"] = &ir.TypeDef{Name: "Note", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "text", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	output, err := Generate(noEnums, Options{SchemaName: "no-enums", ModulePath: "example.com/no-enums", Naming: enumsPackageOn})
	if err != nil {
		t.Fatal(err)
	}
	dir = t.TempDir()
	if err := WriteTypes(output, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "enums")); !os.IsNotExist(err) || output.WritesEnumsPackage() {
		t.Errorf("a schema with no enum gets an enums package: %v", err)
	}
}

// TestEnumsPackageAliasIsKeptFromADependency: enums.go imports the enums
// package as localenums, so with the key on a dependency whose name gives
// that alias takes another. With the key off it keeps it.
func TestEnumsPackageAliasIsKeptFromADependency(t *testing.T) {
	dep := ir.NewSchema("local-enums", ir.SchemaKindGeneral)
	dep.Enums["Shade"] = &ir.EnumDef{Name: "Shade", Values: []ir.EnumValueDef{{Name: "Light", SerializedAs: "light"}}}
	schema := ir.NewSchema("swatches", ir.SchemaKindGeneral)
	schema.Enums["Finish"] = &ir.EnumDef{Name: "Finish", Values: []ir.EnumValueDef{{Name: "Matte", SerializedAs: "matte"}}}
	schema.Imports = []ir.Import{{Package: "@schemas/local-enums", Types: []string{"Shade"}}}
	for _, tc := range []struct {
		naming naming.Naming
		alias  string
	}{{naming.Naming{}, "localenums"}, {enumsPackageOn, "localenums2"}} {
		output, err := Generate(schema, Options{
			SchemaName:        "swatches",
			ModulePath:        "example.com/schemas/types/go/swatches",
			Dependencies:      map[string]*ir.Schema{"local-enums": dep},
			DependencyModules: map[string]string{"local-enums": "example.com/schemas/types/go/local-enums"},
			Naming:            tc.naming,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(output.ImportedEnums) != 1 || output.ImportedEnums[0].ImportAlias != tc.alias {
			t.Fatalf("the dependency's enum is imported as %+v, want the alias %s", output.ImportedEnums, tc.alias)
		}
		dir := t.TempDir()
		if err := WriteTypes(output, dir); err != nil {
			t.Fatal(err)
		}
		// The file parses: no two imports share a name.
		file := parseGoFile(t, filepath.Join(dir, "enums.go"))
		if !strings.Contains(file.source, "type Shade = "+tc.alias+".Shade") {
			t.Errorf("enums.go does not alias Shade through %s", tc.alias)
		}
	}
}

// splitScalarLibrary returns paths with the scalar library's Go module
// replaced by one that has the validation package go.enums_package needs:
// ValidationError and ValidationErrors declared in <module>/validation,
// which has no cgo, and aliased by the binding. The pinned scalar library
// declares both in the binding itself, so the test stands up a copy of the
// module with that one file moved; a library that has the package already
// is returned as it is.
func splitScalarLibrary(t *testing.T, paths naming.LocalPaths) naming.LocalPaths {
	t.Helper()
	if _, err := os.Stat(filepath.Join(paths.ScalarGo, "validation")); err == nil {
		return paths
	}
	const moved = "validation_errors.go"
	source, err := os.ReadFile(filepath.Join(paths.ScalarGo, moved))
	if err != nil {
		t.Fatalf("the scalar library has no %s to move to a validation package: %v", moved, err)
	}
	packageClause := regexp.MustCompile(`(?m)^package (\w+)$`)
	match := packageClause.FindSubmatch(source)
	if match == nil {
		t.Fatalf("%s has no package clause", moved)
	}
	module := naming.Default().ScalarGoModule
	dir := filepath.Join(t.TempDir(), "scalar-go")
	if err := os.MkdirAll(filepath.Join(dir, "validation"), 0o755); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(paths.ScalarGo)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		from := filepath.Join(paths.ScalarGo, name)
		switch {
		case name == moved || strings.HasSuffix(name, "_test.go"):
		case entry.IsDir():
			// The headers and the static archive the binding links.
			if err := os.Symlink(from, filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		default:
			data, err := os.ReadFile(from)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	validation := packageClause.ReplaceAll(source, []byte("package validation"))
	if err := os.WriteFile(filepath.Join(dir, "validation", "validation.go"), validation, 0o644); err != nil {
		t.Fatal(err)
	}
	aliases := "package " + string(match[1]) + `

import "` + module + `/validation"

type ValidationError = validation.ValidationError

type ValidationErrors = validation.ValidationErrors

func NewValidationErrors() ValidationErrors { return validation.NewValidationErrors() }
`
	if err := os.WriteFile(filepath.Join(dir, moved), []byte(aliases), 0o644); err != nil {
		t.Fatal(err)
	}
	paths.ScalarGo = dir
	return paths
}

// TestEnumsPackageInAGeneratedModule writes the two state machine modules
// with go.enums_package = "on" against a scalar library that has the
// validation package, and builds and runs them. A third module has
// go.enum_text_methods on as well: Title() and Action() answer through
// the alias.
//
// The enums package: a test that imports it alone runs with cgo turned off,
// and the package depends on neither the scalar binding, nor the types
// package, nor the dependency's module. The types package of the module
// with no scalars.go builds with cgo off as well.
//
// The types package: it builds and vets, its enums are the enums package's
// types, an imported enum is the dependency's enums package's type, and
// the table's Validate, its JSON decoding and the state machine helpers
// take either name.
func TestEnumsPackageInAGeneratedModule(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated-module run in -short mode")
	}
	paths := splitScalarLibrary(t, testpaths.Local(t))
	enums, db := enumsPackageModules(t, enumsPackageOn)
	root := filepath.Join(t.TempDir(), "types", "go")
	dirs := map[string]string{}
	for name, output := range map[string]*ModuleOutput{stateMachineEnumService: enums, stateMachineService: db} {
		dirs[name] = filepath.Join(root, name)
		if err := SetReplacePaths(output, paths, dirs[name]); err != nil {
			t.Fatal(err)
		}
		if err := WriteTypes(output, dirs[name]); err != nil {
			t.Fatal(err)
		}
	}
	dbDir := dirs[stateMachineService]
	for file, code := range map[string]string{
		filepath.Join("enums", "enums_alone_test.go"): enumsAloneTest,
		"enums_alias_test.go":                         enumsAliasTest,
	} {
		if err := os.WriteFile(filepath.Join(dbDir, file), []byte(code), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A third module, with go.enum_text_methods on as well.
	const enumText = "enum-text"
	text := enumTextOutput(t, naming.Naming{Go: naming.GoConfig{EnumsPackage: naming.GoOn, EnumTextMethods: naming.GoOn}})
	dirs[enumText] = filepath.Join(root, enumText)
	if err := SetReplacePaths(text, paths, dirs[enumText]); err != nil {
		t.Fatal(err)
	}
	if err := WriteTypes(text, dirs[enumText]); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirs[enumText], "enum_text_alias_test.go"), []byte(enumTextAliasTest), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{stateMachineEnumService, stateMachineService, enumText} {
		tidy := exec.Command("go", "mod", "tidy")
		tidy.Dir = dirs[name]
		if out, err := tidy.CombinedOutput(); err != nil {
			// A module that lacks a package the generated code imports is
			// the generated code's fault, not the network's.
			if strings.Contains(string(out), "does not contain package") {
				t.Fatalf("%s imports a package no module has: %v\n%s", name, err, out)
			}
			t.Skipf("go mod tidy failed (likely offline): %v\n%s", err, out)
		}
	}
	goCommand := func(dir string, cgo bool, args ...string) (string, error) {
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		if !cgo {
			cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	dependencies := func(dir string, cgo bool, pkg string) []string {
		out, err := goCommand(dir, cgo, "list", "-deps", pkg)
		if err != nil {
			t.Fatalf("go list -deps %s in %s: %v\n%s", pkg, dir, err, out)
		}
		return strings.Fields(out)
	}
	scalar := naming.Default().ScalarGoModule

	t.Run("the enums package links no cgo", func(t *testing.T) {
		if out, err := goCommand(dbDir, false, "vet", "./enums"); err != nil {
			t.Fatalf("the enums package does not vet with cgo off: %v\n%s", err, out)
		}
		if out, err := goCommand(dbDir, false, "test", "-count=1", "./enums"); err != nil {
			t.Fatalf("the test that imports the enums package alone fails with cgo off: %v\n%s", err, out)
		}
		// Listed with cgo on, as a program that links cgo elsewhere sees
		// the package.
		deps := dependencies(dbDir, true, "./enums")
		for _, refused := range []string{scalar, db.ModulePath, enums.ModulePath, enums.ModulePath + "/enums", "runtime/cgo"} {
			if slices.Contains(deps, refused) {
				t.Errorf("the enums package depends on %s", refused)
			}
		}
		for _, wanted := range []string{db.ModulePath + "/enums", scalar + "/validation"} {
			if !slices.Contains(deps, wanted) {
				t.Errorf("go list -deps ./enums lacks %s: %v", wanted, deps)
			}
		}
		// The check can tell: the types package of the same module does
		// depend on the binding, and does not build with cgo off.
		if !slices.Contains(dependencies(dbDir, true, "."), scalar) {
			t.Errorf("the types package of %s does not depend on the scalar binding %s", db.SchemaName, scalar)
		}
		if out, err := goCommand(dbDir, false, "build", "."); err == nil {
			t.Errorf("the types package of %s builds with cgo off, so the build says nothing of the enums package:\n%s", db.SchemaName, out)
		}

		// A module with no scalars.go: the types package and the enums
		// package both build with cgo off.
		enumsDir := dirs[stateMachineEnumService]
		if out, err := goCommand(enumsDir, false, "build", "./..."); err != nil {
			t.Fatalf("%s does not build with cgo off: %v\n%s", enums.SchemaName, err, out)
		}
		for _, pkg := range []string{".", "./enums"} {
			if deps := dependencies(enumsDir, true, pkg); slices.Contains(deps, scalar) || slices.Contains(deps, "runtime/cgo") {
				t.Errorf("package %s of %s depends on the scalar binding or on cgo", pkg, enums.SchemaName)
			}
		}
	})

	t.Run("the types package aliases the enums package", func(t *testing.T) {
		if out, err := goCommand(dbDir, true, "build", "./..."); err != nil {
			t.Fatalf("%s does not build: %v\n%s", db.SchemaName, err, out)
		}
		if out, err := goCommand(dbDir, true, "vet", "."); err != nil {
			t.Fatalf("the types package of %s does not vet: %v\n%s", db.SchemaName, err, out)
		}
		if out, err := goCommand(dbDir, true, "test", "-count=1", "."); err != nil {
			t.Fatalf("the test of the types package's aliases fails: %v\n%s", err, out)
		}
	})

	t.Run("the alias has Title and Action", func(t *testing.T) {
		if out, err := goCommand(dirs[enumText], true, "vet", "./..."); err != nil {
			t.Fatalf("the module with both keys on does not vet: %v\n%s", err, out)
		}
		if out, err := goCommand(dirs[enumText], true, "test", "-count=1", "."); err != nil {
			t.Fatalf("the test of Title() and Action() through the alias fails: %v\n%s", err, out)
		}
		if out, err := goCommand(dirs[enumText], false, "build", "./enums"); err != nil {
			t.Fatalf("the enums package with Title() and Action() does not build with cgo off: %v\n%s", err, out)
		}
	})
}

// enumTextAliasTest is a test of the types package of enumTextOutput's
// module: Title() and Action() are the enums package's methods, and the
// alias has them.
const enumTextAliasTest = `package types

import (
	"testing"

	localenums "example.com/schemas/types/go/enum-text/enums"
)

func TestTheAliasHasTheTextMethods(t *testing.T) {
	var problem UploadProblem = localenums.UploadProblem_TOO_LARGE
	if problem.Title() != "The upload was refused" || problem.Action() != "Pick a smaller file and try again." {
		t.Fatalf("Title() %q, Action() %q", problem.Title(), problem.Action())
	}
	if UploadProblem_WRONG_TYPE.Title() != localenums.UploadProblem_WRONG_TYPE.Title() || UploadProblem_WRONG_TYPE.Action() != "" || UploadProblem_UNKNOWN.Title() != "" {
		t.Fatalf("WRONG_TYPE %q %q, UNKNOWN %q", UploadProblem_WRONG_TYPE.Title(), UploadProblem_WRONG_TYPE.Action(), UploadProblem_UNKNOWN.Title())
	}
}
`

// enumsAloneTest is a test of fixture-state-machine-db's enums package that
// imports that package and the standard library, nothing else.
const enumsAloneTest = `package enums_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"example.com/schemas/types/go/fixture-state-machine-db/enums"
)

func TestTheEnumsStandAlone(t *testing.T) {
	const open = string(enums.TicketState_Open)
	if open != "open" || enums.TicketState_InProgress.String() != "in_progress" {
		t.Fatalf("members %q %q", open, enums.TicketState_InProgress)
	}
	want := []enums.TicketState{enums.TicketState_Open, enums.TicketState_InProgress, enums.TicketState_Resolved, enums.TicketState_Closed}
	if got := enums.TicketState("").Values(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Values() = %v, want %v", got, want)
	}
	if !enums.ReviewOutcome_RETRY.IsValid() || enums.ReviewOutcome("LATER").IsValid() {
		t.Fatal("IsValid does not tell a member from another string")
	}
	if ok, errs := enums.Escalation_Raised.Validate(); !ok || errs != nil {
		t.Fatalf("Validate() of a member = %t, %v", ok, errs)
	}
	var errs []enums.ValidationError
	_, errs = enums.Escalation("shouted").Validate()
	if len(errs) != 1 || errs[0].Validator != "enum" {
		t.Fatalf("Validate() of another string = %+v", errs)
	}
	if _, errs = enums.SignOffStep("").ValidateRequired(); len(errs) != 1 || errs[0].Validator != "required" {
		t.Fatalf("ValidateRequired() of the empty string = %+v", errs)
	}
}

func TestTheEnumsReadJSON(t *testing.T) {
	var state enums.TicketState
	if err := json.Unmarshal([]byte(` + "`" + `"resolved"` + "`" + `), &state); err != nil || state != enums.TicketState_Resolved {
		t.Fatalf("decoded %q, %v", state, err)
	}
	if err := json.Unmarshal([]byte("null"), &state); err != nil || state != enums.TicketState_Resolved {
		t.Fatalf("null left %q, %v", state, err)
	}
	var typeErr *json.UnmarshalTypeError
	err := json.Unmarshal([]byte(` + "`" + `"reopened"` + "`" + `), &state)
	if !errors.As(err, &typeErr) || typeErr.Type != reflect.TypeFor[enums.TicketState]() || state != enums.TicketState_Resolved {
		t.Fatalf("a string that is no member: %v, state %q", err, state)
	}
	if encoded, err := json.Marshal(enums.SignOffStep_Granted); err != nil || string(encoded) != ` + "`" + `"granted"` + "`" + ` {
		t.Fatalf("encoded %s, %v", encoded, err)
	}
}
`

// enumsAliasTest is a test of fixture-state-machine-db's types package: its
// enum names and the enums packages' are one type each.
const enumsAliasTest = `package types

import (
	"encoding/json"
	"reflect"
	"testing"

	dependencytypes "example.com/schemas/types/go/fixture-state-machine-enums"
	dependencyenums "example.com/schemas/types/go/fixture-state-machine-enums/enums"
	localenums "example.com/schemas/types/go/fixture-state-machine-db/enums"
)

// takesTypes and takesEnums each take the other package's name for the
// type.
func takesTypes(state TicketState) localenums.TicketState { return state }
func takesEnums(state localenums.TicketState) TicketState { return state }

func TestTheAliasesAreTheEnumsPackagesTypes(t *testing.T) {
	var state localenums.TicketState = TicketState_Open
	var back TicketState = localenums.TicketState_Closed
	if takesTypes(localenums.TicketState_Resolved) != TicketState_Resolved || takesEnums(TicketState_Resolved) != localenums.TicketState_Resolved {
		t.Fatal("a member differs between the packages")
	}
	if state != localenums.TicketState_Open || back != TicketState_Closed {
		t.Fatalf("assigned %q and %q", state, back)
	}
	if reflect.TypeFor[TicketState]() != reflect.TypeFor[localenums.TicketState]() {
		t.Fatal("TicketState is not the enums package's type")
	}
	// The constants keep their type and stay constants.
	const open = string(TicketState_Open)
	states := map[TicketState]bool{localenums.TicketState_Open: true}
	if open != "open" || !states[TicketState_Open] {
		t.Fatalf("constant %q, states %v", open, states)
	}
	if !reflect.DeepEqual(TicketState("").Values(), localenums.TicketState("").Values()) || len(TicketState("").Values()) != 4 {
		t.Fatalf("Values() through the alias = %v", TicketState("").Values())
	}

	// An imported enum is the type of the dependency's enums package,
	// under the dependency's types package's name and under this one's.
	var status dependencyenums.AccountStatus = AccountStatus_Active
	var imported dependencytypes.AccountStatus = status
	if reflect.TypeFor[AccountStatus]() != reflect.TypeFor[dependencyenums.AccountStatus]() || imported != AccountStatus_Active {
		t.Fatal("AccountStatus is not the dependency's enums package's type")
	}
}

func TestTheEnumMethodsReturnTheTypesPackagesErrors(t *testing.T) {
	// Validate is the enums package's method. Its errors are the
	// ValidationError that scalars.go declares.
	var errs []ValidationError
	_, errs = TicketState("reopened").Validate()
	if len(errs) != 1 || errs[0].Validator != "enum" {
		t.Fatalf("Validate() = %+v", errs)
	}
	fieldErrors := NewValidationErrors()
	fieldErrors.SetFieldErrors("state", errs)
	if got := fieldErrors.GetFieldErrors("state"); len(got) != 1 {
		t.Fatalf("field errors %+v", fieldErrors)
	}
}

func TestTheTypesTakeEitherName(t *testing.T) {
	var ticket Ticket
	if err := json.Unmarshal([]byte(` + "`" + `{"id":"7f1f3a52-55a4-4d0c-8a0e-2f6f6f0f2b11","subject":"refund","state":"in_progress","review":"RETRY","accountStatus":"suspended","signOff":{"step":"granted"},"updatedAt":"2026-01-02T03:04:05Z"}` + "`" + `), &ticket); err != nil {
		t.Fatal(err)
	}
	if ticket.State != localenums.TicketState_InProgress || ticket.AccountStatus != dependencyenums.AccountStatus_Suspended {
		t.Fatalf("decoded state %q, account status %q", ticket.State, ticket.AccountStatus)
	}
	if errs := ticket.Validate(); errs.HasErrors() {
		t.Fatalf("Validate() of a ticket = %+v", errs)
	}
	ticket.State = localenums.TicketState("reopened")
	if errs := ticket.Validate(); errs.GetFieldErrors("state") == nil {
		t.Fatalf("Validate() accepts the state %q: %+v", ticket.State, errs)
	}
	if err := json.Unmarshal([]byte(` + "`" + `{"state":"reopened"}` + "`" + `), &ticket); err == nil {
		t.Fatal("a ticket decodes a state that is no member")
	}

	// The state machine helpers take the enums package's members.
	if !TicketCanTransitionState(localenums.TicketState_Open, TicketState_Resolved) || TicketCanTransitionState(localenums.TicketState_Closed, localenums.TicketState_Open) {
		t.Fatal("TicketCanTransitionState differs for the enums package's members")
	}
	if !TicketCanTransitionAccountStatus(dependencyenums.AccountStatus_Active, AccountStatus_Closed) {
		t.Fatal("TicketCanTransitionAccountStatus refuses the dependency's enums package's members")
	}
}
`
