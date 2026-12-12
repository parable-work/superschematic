package generator

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/pygen"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// hostileSentinel starts a line of hostileSchemaText. Written raw at the
// start of a line of generated Rust or Python, it is schema text that left
// the comment or literal it was written into, and it parses as neither
// language, so a parse of the file fails too.
const hostileSentinel = ")]}> HOSTILE"

// hostileSchemaText is schema text that ends a Rust or Python string
// literal, a line comment, a doc comment or a docstring early when it is
// written as it is: quotes of each kind, a backslash, a newline, a
// carriage return and the line and paragraph separators each followed by
// hostileSentinel, a block comment's close and open, a backtick, ${, a
// format placeholder, NUL, BEL, DEL and a right-to-left override, which
// rustc refuses unescaped in a literal or a comment, and a fenced and an
// indented code block, which rustdoc would run as doctests.
var hostileSchemaText = strings.Join([]string{
	`q" apos' triple""" triple''' bs\ end-bs\`,
	"lf\n" + hostileSentinel + " lf",
	"cr\r" + hostileSentinel + " cr",
	"crlf\r\n" + hostileSentinel + " crlf",
	"ls " + hostileSentinel + " ls",
	"ps " + hostileSentinel + " ps",
	"tab\t close*/ open/* tick` dollar${x} brace{x}{} hash# nul\x00 bell\x07 del\x7f rlo‮ end\\",
	"\n```\nstd::process::exit(1);\n```\n\n    std::process::exit(2);\n",
}, " ")

// hostileTextFields are the IR string fields that hold free-form text a
// schema writes: descriptions, comments, titles, labels and the other
// sentences the generators carry into doc comments, docstrings and string
// literals.
var hostileTextFields = map[string]bool{
	"Description": true, "Comment": true, "Title": true, "Label": true,
	"Reason": true, "HiddenReason": true, "Example": true, "Placeholder": true,
	"Purpose": true, "Instruction": true, "UseWhen": true, "DoNotUseWhen": true,
	"CommonCorrection": true, "Meaning": true, "Success": true,
	"CreateLabel": true, "ActiveForm": true, "Doc": true,
	// @table and @column names.
	"SQLName": true,
}

// hostilePathSegment is a segment of a route path that ends a Rust or
// Python string literal or a doc comment early, or is a placeholder in a
// Rust format string or a verb of a Go fmt format, if it is written as
// it is.
const hostilePathSegment = "h\"q\\b'n\nr\rl\u2028{ }}#%d%"

// hostileEmptyDocs are the definitions whose description and comment
// hostilize sets even when the schema leaves them empty.
var hostileEmptyDocs = map[reflect.Type]bool{
	reflect.TypeFor[ir.TypeDef]():      true,
	reflect.TypeFor[ir.FieldDef]():     true,
	reflect.TypeFor[ir.EnumDef]():      true,
	reflect.TypeFor[ir.EnumValueDef](): true,
	reflect.TypeFor[ir.ScalarDef]():    true,
	reflect.TypeFor[ir.UnionDef]():     true,
}

// hostilize sets every free-form text field reachable from v
// (hostileTextFields), a description or a comment even when it is empty
// and any other when it holds text, and each enum value's wire value, to
// hostileSchemaText followed by a number of its own, since some must
// differ (two tools' titles, two values of an enum), and each DB table's
// name; it adds hostilePathSegment to each @rest path. It returns how many
// it set.
func hostilize(v reflect.Value, seen map[uintptr]bool) int {
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() || seen[v.Pointer()] {
			return 0
		}
		seen[v.Pointer()] = true
		return hostilize(v.Elem(), seen)
	case reflect.Interface:
		if v.IsNil() {
			return 0
		}
		return hostilize(v.Elem(), seen)
	case reflect.Struct:
		set := 0
		if value, ok := v.Addr().Interface().(*ir.EnumValueDef); ok {
			value.SerializedAs = hostileText(len(seen))
			set++
		}
		for i := 0; i < v.NumField(); i++ {
			field, info := v.Field(i), v.Type().Field(i)
			if !info.IsExported() {
				continue
			}
			if field.Kind() == reflect.String {
				switch {
				case info.Name == "RestPath" && field.String() != "":
					field.SetString(strings.TrimSuffix(field.String(), "/") + "/" + hostilePathSegment)
					set++
				case (info.Name == "Description" || info.Name == "Comment") && hostileEmptyDocs[v.Type()],
					info.Name == "SQLName" && isDBTable(v),
					hostileTextFields[info.Name] && field.String() != "":
					field.SetString(hostileText(len(seen)))
					set++
				}
				continue
			}
			set += hostilize(field, seen)
		}
		return set
	case reflect.Slice, reflect.Array:
		set := 0
		for i := 0; i < v.Len(); i++ {
			if elem := v.Index(i); elem.Kind() == reflect.Struct && elem.CanAddr() || elem.Kind() != reflect.Struct {
				set += hostilize(elem, seen)
			}
		}
		return set
	case reflect.Map:
		set := 0
		for _, key := range v.MapKeys() {
			elem := v.MapIndex(key)
			if elem.Kind() == reflect.Struct {
				copied := reflect.New(elem.Type()).Elem()
				copied.Set(elem)
				set += hostilize(copied, seen)
				v.SetMapIndex(key, copied)
				continue
			}
			set += hostilize(elem, seen)
		}
		return set
	}
	return 0
}

// hostilizeSchema is hostilize over schema, with its defaults hostile
// too: a default that names an enum member is the member's hostile wire
// value, and a plain string field (or argument) with no rules on its value,
// which may take any text, takes hostile text as its default, whether or
// not the schema gives it one. It returns how many it set.
func hostilizeSchema(schema *ir.Schema) int {
	type enumDefault struct {
		def    *string
		enum   *ir.EnumDef
		member int
	}
	var enumDefaults []enumDefault
	var textDefaults []**string
	visit := func(ref ir.TypeRef, def **string, rules ir.ValueRules, fixed bool) {
		if ref.IsArray || ref.IsMap {
			return
		}
		if e := schema.Enums[ref.Name]; e != nil && *def != nil {
			for i, v := range e.Values {
				if v.Serialized() == **def || v.Name == **def {
					enumDefaults = append(enumDefaults, enumDefault{*def, e, i})
					return
				}
			}
			return
		}
		if ref.Name == "string" && !fixed && reflect.ValueOf(rules).IsZero() {
			textDefaults = append(textDefaults, def)
		}
	}
	fields := func(fds []*ir.FieldDef) {
		for _, fd := range fds {
			if fd == nil {
				continue
			}
			visit(fd.TypeRef, &fd.Default, fd.ValueRules, fd.Key || fd.AutoGenerated || fd.Relation != nil)
			for _, arg := range fd.Arguments {
				if arg != nil {
					// A sort, a search or a reference names what it reads,
					// in a grammar of its own.
					visit(arg.TypeRef, &arg.Default, arg.ValueRules, len(arg.Sort) > 0 || arg.Search || arg.References != nil || arg.Encrypted)
				}
			}
		}
	}
	for _, defs := range []map[string]*ir.TypeDef{schema.Types, schema.Inputs} {
		for _, td := range defs {
			if td != nil {
				fields(td.Fields)
			}
		}
	}
	for _, set := range schema.OperationSets {
		if set != nil {
			fields(set.Operations)
		}
	}
	set := hostilize(reflect.ValueOf(schema), map[uintptr]bool{})
	for _, d := range enumDefaults {
		*d.def = d.enum.Values[d.member].Serialized()
		set++
	}
	for _, def := range textDefaults {
		text := hostileText(0)
		*def = &text
		set++
	}
	return set
}

// isDBTable reports whether v is the ir.TypeDef of a DB table, whose
// table name hostilize sets even when the schema leaves it to the type's
// name.
func isDBTable(v reflect.Value) bool {
	td, ok := v.Addr().Interface().(*ir.TypeDef)
	return ok && td.Role == ir.RoleDBTable && !td.JsonField
}

// TestRustAndPythonCarryHostileSchemaText generates the Rust and Python
// types, SDKs and Rust server of fixtures whose free-form text, every
// description, comment, title and label, every enum wire value and every
// default a plain string or an enum takes, is hostileSchemaText
// (hostilizeSchema), and checks each Rust, Python and TOML file: no raw
// carriage return or right-to-left override, no line that starts with
// text that left its comment or literal, and each file parses (rustfmt,
// python3's compile with warnings as errors, tomllib). A DB table's name
// (@table) is hostile text too. HOSTILE_SERVICES, a comma-separated list
// of fixtures, replaces the default ones, and HOSTILE_KEEP names a
// directory to write the output in, to build it with cargo by hand.
func TestRustAndPythonCarryHostileSchemaText(t *testing.T) {
	clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	languages := map[string]any{
		"python": map[string]any{"enabled": true},
		"rust":   map[string]any{"enabled": true},
	}
	root := t.TempDir()
	if dir := os.Getenv("HOSTILE_KEEP"); dir != "" {
		root = dir
	}
	set := 0
	load := func(service string) (*ir.Schema, error) {
		schema, err := loader.LoadService(filepath.Join(tsFixtures, service))
		if err == nil {
			set += hostilizeSchema(schema)
		}
		return schema, err
	}
	services := []string{"fixture-general", "fixture-api", "fixture-env-python", "fixture-mcp", "fixture-tracker-db", "fixture-tracker-api"}
	if extra := os.Getenv("HOSTILE_SERVICES"); extra != "" {
		services = strings.Split(extra, ",")
	}
	for _, service := range services {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		set += hostilizeSchema(schema)
		if schema.Kind == ir.SchemaKindDB {
			// A database always writes its Go types and ORM, another
			// generator's text: its Rust and Python types are written
			// alone, where an API that depends on it finds them.
			writeHostileDBTypes(t, root, service, schema, cfg.Dependencies, load)
			continue
		}
		cfg.Outputs = map[string]any{"types": languages}
		if len(schema.OperationSets) > 0 {
			cfg.Outputs["sdk"] = languages
			cfg.Outputs["api"] = map[string]any{"enabled": true, "language": APILanguageRust}
			manualEncryptedOperations(schema)
		}
		// One output root holds every service, so an API's crates find
		// the types crate of the database it depends on.
		paths := testpaths.Local(t)
		if _, err := Run(schema, cfg, Options{OutputRoot: root, Naming: naming.Default(), Paths: paths, Clock: clock, LoadDependency: load}); err != nil {
			t.Errorf("run %s: %v", service, err)
		}
	}
	if set == 0 {
		t.Fatal("the fixtures hold no free-form text")
	}
	checkHostileOutput(t, root)
}

// writeHostileDBTypes writes the Rust and Python types of the database
// service, as Run writes them, under root.
func writeHostileDBTypes(t *testing.T, root, service string, schema *ir.Schema, dependencies []schemaconfig.ServiceDependency, load func(string) (*ir.Schema, error)) {
	t.Helper()
	names := naming.Default()
	core, err := assembleCore(names)
	if err != nil {
		t.Fatal(err)
	}
	deps := map[string]*ir.Schema{}
	crates := map[string]string{}
	for _, dep := range dependencies {
		depSchema, err := load(dep.Name)
		if err != nil {
			t.Fatalf("load %s: %v", dep.Name, err)
		}
		deps[dep.Name], crates[dep.Name] = depSchema, names.RustTypesCrate(dep.Name)
	}
	rust, err := rustgen.Generate(schema, rustgen.Options{SchemaName: service, Dependencies: deps, DependencyCrates: crates, Naming: names, Registry: core})
	if err != nil {
		t.Fatalf("rust types for %s: %v", service, err)
	}
	dir := TypesDir(root, "rust", service)
	if err := rustgen.SetLocalPaths(rust, testpaths.Local(t), dir); err != nil {
		t.Fatal(err)
	}
	if err := rustgen.WriteTypes(rust, dir); err != nil {
		t.Fatalf("rust types for %s: %v", service, err)
	}
	python, err := pygen.Generate(schema, pygen.Options{SchemaName: service, Dependencies: deps, Naming: names, Registry: core})
	if err != nil {
		t.Fatalf("python types for %s: %v", service, err)
	}
	if err := pygen.WriteTypes(python, TypesDir(root, "python", service)); err != nil {
		t.Fatalf("python types for %s: %v", service, err)
	}
}

// checkHostileOutput checks every Rust, Python and TOML file under root as
// TestRustAndPythonCarryHostileSchemaText describes.
func checkHostileOutput(t *testing.T, root string) {
	t.Helper()
	rustfmt, _ := exec.LookPath("rustfmt")
	python, _ := exec.LookPath("python3")
	var rust, py, toml []string
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		ext := filepath.Ext(path)
		if ext != ".rs" && ext != ".py" && ext != ".toml" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if bytes.ContainsRune(data, '\r') {
			t.Errorf("%s holds a raw carriage return", rel)
		}
		if ext == ".rs" && bytes.ContainsRune(data, '‮') {
			t.Errorf("%s holds a raw right-to-left override, which rustc refuses", rel)
		}
		for i, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), hostileSentinel) {
				t.Errorf("%s:%d: schema text left its comment or literal: %s", rel, i+1, line)
			}
		}
		switch ext {
		case ".rs":
			rust = append(rust, path)
		case ".py":
			py = append(py, path)
		case ".toml":
			toml = append(toml, path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(rust) == 0 || len(py) == 0 {
		t.Fatalf("generated %d Rust and %d Python files", len(rust), len(py))
	}
	checkNoDoctests(t, root, toml)
	if testing.Short() {
		t.Skip("skipping the parse of the generated files in -short mode")
	}
	if rustfmt != "" {
		for _, path := range rust {
			source, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// From stdin, rustfmt parses the file alone, not the modules
			// it declares.
			cmd := exec.Command(rustfmt, "--edition", "2024", "--emit", "stdout")
			cmd.Stdin = bytes.NewReader(source)
			if out, err := cmd.CombinedOutput(); err != nil {
				rel, _ := filepath.Rel(root, path)
				t.Errorf("rustfmt does not parse %s: %v\n%s", rel, err, firstLines(string(out), 20))
			}
		}
	}
	if python != "" {
		script := `
import sys, tomllib, warnings
warnings.simplefilter("error")
failed = False
for path in sys.argv[1:]:
    try:
        with open(path, "rb") as source:
            data = source.read()
        if path.endswith(".toml"):
            tomllib.loads(data.decode("utf-8"))
        else:
            compile(data, path, "exec")
    except Exception as error:
        failed = True
        print(f"{path}: {error!r}")
sys.exit(1 if failed else 0)
`
		args := append([]string{"-B", "-c", script}, append(py, toml...)...)
		if out, err := exec.Command(python, args...).CombinedOutput(); err != nil {
			t.Errorf("python3 does not parse the generated Python and TOML: %v\n%s", err, out)
		}
	}
}

// checkNoDoctests holds each generated library crate among manifests, a
// Cargo.toml beside a src/lib.rs that superschematic writes on each build
// (not a scaffold, which is the project's), to [lib] doctest = false: its
// doc comments carry the schema's descriptions, and a fenced or indented
// block in one would be a doctest that cargo test compiles and runs
// (#1223).
func checkNoDoctests(t *testing.T, root string, manifests []string) {
	t.Helper()
	crates := 0
	for _, path := range manifests {
		if filepath.Base(path) != "Cargo.toml" {
			continue
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(path), "src", "lib.rs")); err != nil {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "as a scaffold") {
			continue
		}
		var manifest struct {
			Lib struct {
				Doctest *bool `toml:"doctest"`
			} `toml:"lib"`
		}
		rel, _ := filepath.Rel(root, path)
		if _, err := toml.Decode(string(data), &manifest); err != nil {
			t.Errorf("%s: %v", rel, err)
			continue
		}
		crates++
		if manifest.Lib.Doctest == nil || *manifest.Lib.Doctest {
			t.Errorf("%s runs its doc comments, which hold schema text, as doctests: set [lib] doctest = false", rel)
		}
	}
	if crates == 0 {
		t.Error("generated no Rust library crate")
	}
}

var hostileCount int

// hostileText is hostileSchemaText followed by a number no other call
// returns.
func hostileText(int) string {
	hostileCount++
	return fmt.Sprintf("%s #%d", hostileSchemaText, hostileCount)
}

func firstLines(s string, n int) string {
	lines := strings.SplitN(s, "\n", n+1)
	if len(lines) > n {
		lines = append(lines[:n], fmt.Sprintf("... (%d more bytes)", len(s)))
	}
	return strings.Join(lines, "\n")
}
