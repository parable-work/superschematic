// Package tsuigen writes the form and record models of an API, typed from
// its schema, and React's components over them, as a TypeScript package
// beside the API's TypeScript SDK (#699): a form model per input type and
// per operation's other arguments, a record model per result type, where a
// reference's choices come from (RefersTo, D61), and a resource model per
// table the API's @tableOperations serve (D106): its list, its detail, its
// create and edit forms and its actions, with the caller's permissions
// from GET auth/me; and the identity model, the user model's operations
// (D50) the API serves, which the sign-in, account, users and roles pages
// take.
//
// A model holds no UI library: its fields, their controls, labels and
// rules, its validation through the types package's validators, which the
// SDK's methods run, and the call of the operation's SDK method. Every
// label, control, rule and display shape is uimodel's, the core's shared
// reading of a schema that the Topcoat extension renders as Rust; this
// package only writes it as TypeScript. runtime.ts reads and writes a
// form's controls and a list's; react.tsx renders the models for React,
// the resources' views and the identity pages among them, as components
// with no router.
//
// The package hangs off the API's config, outputs.sdk.typescript.ui, and
// is written to ui/typescript/<api> as <scope>/<api>-ui, a member of the
// Bun workspace that depends on the API's SDK and types package. Every
// Site that calls the API imports the one package.
package tsuigen

import (
	"fmt"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sdkgen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/uimodel"
)

// Name is the generator's name in the build log.
const Name = "ui-typescript"

// Options are what Generate reads: the API's schema and its dependencies,
// its routes, and its TypeScript SDK.
type Options struct {
	Schema       *ir.Schema
	Dependencies map[string]*ir.Schema
	API          *apigen.APIOutput
	SDK          *sdkgen.SDKOutput
	Naming       naming.Naming
	// Note is told why something has no model: "no form for
	// accounts.export: it answers a file". Nil drops the notes.
	Note func(string)
}

// Package is what the generator writes for one API.
type Package struct {
	// Name is the package's npm name, <scope>/<api>-ui; SDKPackage and
	// TypesPackage the API's SDK and types package it imports, SDKClass
	// the SDK's root class, the client each model's call takes.
	Name         string
	Service      string
	SDKPackage   string
	TypesPackage string
	SDKClass     string
	Author       string

	// Enums are the option lists of the enums the models name.
	Enums []*Enum
	// Choices are the sources of the references the models hold.
	Choices []*Choice
	// Forms are the form models, each after the ones it nests.
	Forms []*Form
	// Records are the record models, in the order they were built.
	Records []*Record
	// Operations are the operation models, by their tool names.
	Operations []*Operation
	// Resources are the resources the API's @tableOperations serve, in
	// the order the schema first names each.
	Resources []*Resource
	// Permissions is the operation model of GET auth/me, which answers
	// the caller's permissions, empty when the API serves none.
	Permissions string
	// Identity is the identity model: the user model's operations (D50)
	// the identity pages take, by what each does, empty when the API
	// serves none.
	Identity []IdentityEntry
	// LiveClass is the class of the SDK's live client (#698), which a
	// @subscribable list reads through, and LivePackage the entry it is
	// imported from; both empty when no list reads through it.
	LiveClass   string
	LivePackage string
}

// Enum is the options of one enum: <Enum>Options.
type Enum struct {
	Const   string
	Name    string
	Options []uimodel.Option
}

// Generate builds the models of the API opts describes.
func Generate(opts Options) (*Package, error) {
	if opts.Schema == nil || opts.API == nil || opts.SDK == nil {
		return nil, fmt.Errorf("tsuigen: a schema, its API and its SDK are required")
	}
	n := opts.Naming.OrDefault()
	g := &generator{
		opts:     opts,
		schemas:  schemasOf(opts.Schema, opts.Dependencies),
		enums:    map[string]*Enum{},
		choices:  map[string]*Choice{},
		forms:    map[string]*Form{},
		records:  map[string]*Record{},
		consts:   map[string]string{},
		notified: map[string]bool{},
		modeled:  map[*ir.FieldDef]modeled{},
	}
	g.formBuilder = uimodel.NewForms(g.schemas, g.note)
	g.recordBuilder = uimodel.NewRecords(g.schemas)
	g.pkg = &Package{
		Name:         NpmPackage(n, opts.Schema.Name),
		Service:      opts.Schema.Name,
		SDKPackage:   opts.SDK.PackageName,
		TypesPackage: opts.SDK.TypesPackage,
		SDKClass:     opts.SDK.SDKClassName,
		Author:       opts.SDK.Author,
	}
	if err := g.operations(); err != nil {
		return nil, err
	}
	g.permissions()
	g.identity()
	if err := g.resources(); err != nil {
		return nil, err
	}
	for _, rec := range g.recordBuilder.All() {
		g.recordOf(rec)
	}
	g.finish()
	return g.pkg, nil
}

// NpmPackage is the npm name of an API's form and record models.
func NpmPackage(n naming.Naming, service string) string {
	return n.OrDefault().NpmServicePackage(service) + "-ui"
}

// schemasOf is the API's schema, then its dependencies by name.
func schemasOf(schema *ir.Schema, dependencies map[string]*ir.Schema) uimodel.Schemas {
	out := uimodel.Schemas{schema}
	names := make([]string, 0, len(dependencies))
	for name := range dependencies {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if dependencies[name] != nil {
			out = append(out, dependencies[name])
		}
	}
	return out
}

type generator struct {
	opts          Options
	schemas       uimodel.Schemas
	formBuilder   *uimodel.Forms
	recordBuilder *uimodel.Records
	pkg           *Package
	enums         map[string]*Enum
	choices       map[string]*Choice
	forms         map[string]*Form
	records       map[string]*Record
	// consts are the TypeScript names taken, by what took them.
	consts   map[string]string
	notified map[string]bool
	// modeled are the operations that have a model, by their
	// declarations.
	modeled map[*ir.FieldDef]modeled
}

// modeled is an operation's model, its SDK method and the method's
// namespace.
type modeled struct {
	op *Operation
	ep sdkgen.EndpointInfo
	ns sdkgen.NamespaceInfo
}

func (g *generator) note(text string) {
	if g.opts.Note != nil && !g.notified[text] {
		g.notified[text] = true
		g.opts.Note(text)
	}
}

// claim takes a TypeScript name for what, or reports that another took it.
func (g *generator) claim(name, what string) error {
	if other, taken := g.consts[name]; taken && other != what {
		return fmt.Errorf("tsuigen: %s and %s would both be named %s", other, what, name)
	}
	g.consts[name] = what
	return nil
}

// enum is the options const of enum, added once.
func (g *generator) enum(enum *ir.EnumDef) *Enum {
	if e, ok := g.enums[enum.Name]; ok {
		return e
	}
	e := &Enum{Const: typeIdent(enum.Name) + "Options", Name: enum.Name, Options: uimodel.EnumOptions(enum)}
	g.enums[enum.Name] = e
	return e
}

// typeIdent is a schema type's name in TypeScript, as its types package
// names it.
func typeIdent(name string) string { return sdkgen.TypeIdentifier(name) }

// finish sorts what the package lists by name.
func (g *generator) finish() {
	for _, e := range g.enums {
		g.pkg.Enums = append(g.pkg.Enums, e)
	}
	sort.Slice(g.pkg.Enums, func(i, j int) bool { return g.pkg.Enums[i].Const < g.pkg.Enums[j].Const })
	for _, c := range g.choices {
		g.pkg.Choices = append(g.pkg.Choices, c)
	}
	sort.Slice(g.pkg.Choices, func(i, j int) bool { return g.pkg.Choices[i].Const < g.pkg.Choices[j].Const })
	sort.Slice(g.pkg.Operations, func(i, j int) bool { return g.pkg.Operations[i].Tool < g.pkg.Operations[j].Tool })
}

// TypeImports are the types package's types the models name, sorted.
func (p *Package) TypeImports() []string {
	seen := map[string]bool{}
	for _, f := range p.Forms {
		seen[f.TSType] = true
	}
	for _, r := range p.Records {
		seen[r.TSType] = true
	}
	return sortedKeys(seen)
}

// ValidatorImports are the types package's validators the forms call, sorted.
func (p *Package) ValidatorImports() []string {
	seen := map[string]bool{}
	for _, f := range p.Forms {
		if f.Validator != "" {
			seen[f.Validator] = true
		}
	}
	return sortedKeys(seen)
}

// HasChoices reports whether a model holds a reference.
func (p *Package) HasChoices() bool { return len(p.Choices) > 0 }

func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// lowerFirst is name with its first letter lower case: a const's name.
func lowerFirst(name string) string {
	if name == "" {
		return name
	}
	return strings.ToLower(name[:1]) + name[1:]
}

// property is name as a TypeScript property: bare when it is an
// identifier, else quoted.
func property(name string) string {
	if isIdentifier(name) {
		return name
	}
	return tsutil.Quote(name)
}

// member is the access of name on expr: expr.name, or expr['na-me'].
func member(expr, name string) string {
	if isIdentifier(name) {
		return expr + "." + name
	}
	return expr + "[" + tsutil.Quote(name) + "]"
}

func isIdentifier(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r == '_' || r == '$' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z':
		case i > 0 && r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return true
}
