package cigen

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// TestFormulasWorkersCIOf (#1314): the TypeScript servers, jobs and workers with
// a sql edge to a database one of whose tables gives a Formulas field its
// source are listed under the package [paths] formulas_typescript names. A
// Go server over the same database, a TypeScript server over a database
// whose formulas name their functions, a stack with no such database, one
// with no formulas key, and a package outside the repository, which is
// logged, list none.
func TestFormulasWorkersCIOf(t *testing.T) {
	formulas := func(formula string) []ir.BehaviorRef {
		return []ir.BehaviorRef{{Name: "Formulas", Implements: true, Config: json.RawMessage(`{"permission": "lines.compute", "fields": {"subtotal": {"from": ["quantity"], ` + formula + `}}}`)}}
	}
	schemas := map[string]*ir.Schema{
		"lines-db": {Name: "lines-db", Kind: ir.SchemaKindDB, Types: map[string]*ir.TypeDef{
			"Line": {Name: "Line", Role: ir.RoleDBTable, Behaviors: formulas(`"source": "({ quantity }) => quantity * 2"`)},
		}},
		"named-db": {Name: "named-db", Kind: ir.SchemaKindDB, Types: map[string]*ir.TypeDef{
			"Line": {Name: "Line", Role: ir.RoleDBTable, Behaviors: formulas(`"function": "lines.subtotal"`)},
		}},
		"plain-db": {Name: "plain-db", Kind: ir.SchemaKindDB},
	}
	load := func(name string) (*ir.Schema, error) {
		if schema, ok := schemas[name]; ok {
			return schema, nil
		}
		return nil, errors.New("no such service")
	}
	sql := func(from, db string) *ir.Edge {
		return &ir.Edge{Kind: ir.EdgeSQL, From: from, Service: ir.ServiceRef{Name: db}}
	}
	envs := []*ir.ResolvedEnvironment{{
		Deployables: []*ir.ResolvedDeployable{
			{Name: "lines", Kind: ir.DeployableServer, Language: registry.APILanguageTypeScript},
			{Name: "lines-sweep", Kind: ir.DeployableJob, Language: registry.APILanguageTypeScript},
			{Name: "lines-settle", Kind: ir.DeployableWorker, Language: registry.APILanguageTypeScript},
			{Name: "ledger", Kind: ir.DeployableServer, Language: registry.APILanguageGo},
			{Name: "named", Kind: ir.DeployableServer, Language: registry.APILanguageTypeScript},
			{Name: "catalog", Kind: ir.DeployableServer, Language: registry.APILanguageTypeScript},
			{Name: "lines-db", Kind: ir.DeployableDatabase},
		},
		Edges: []*ir.Edge{
			sql("lines-sweep", "lines-db"),
			sql("lines", "lines-db"),
			sql("lines-settle", "lines-db"),
			sql("lines", "plain-db"),
			sql("ledger", "lines-db"),
			sql("named", "named-db"),
			sql("catalog", "plain-db"),
			sql("catalog", "gone-db"),
			{Kind: ir.EdgeHTTP, From: "catalog", Service: ir.ServiceRef{Name: "lines-db"}},
		},
	}, {
		// A second environment of the same stack names each one once.
		Deployables: []*ir.ResolvedDeployable{{Name: "lines", Kind: ir.DeployableServer, Language: registry.APILanguageTypeScript}},
		Edges:       []*ir.Edge{sql("lines", "lines-db")},
	}}
	rel := func(what, p string) (string, error) {
		if !strings.HasPrefix(p, "/repo/") {
			return "", errors.New(what + " " + p + " lies outside the repository")
		}
		return p[len("/repo/"):], nil
	}
	const pkg = "/repo/vendor/ss/runtime/formulas/typescript"
	for _, tc := range []struct {
		name       string
		paths      naming.LocalPaths
		envs       []*ir.ResolvedEnvironment
		pkg        string
		typeScript []string
		logged     string
	}{
		{"the key set", naming.LocalPaths{FormulasTypeScript: pkg}, envs, "vendor/ss/runtime/formulas/typescript", []string{"lines", "lines-settle", "lines-sweep"}, ""},
		{"a package of its own, in no checkout", naming.LocalPaths{FormulasTypeScript: "/repo/evaluator"}, envs, "evaluator", []string{"lines", "lines-settle", "lines-sweep"}, ""},
		{"no formulas key", naming.LocalPaths{RulesTypeScript: "/repo/vendor/ss/runtime/rules/typescript"}, envs, "", nil, ""},
		{"no source", naming.LocalPaths{FormulasTypeScript: pkg}, []*ir.ResolvedEnvironment{{Deployables: envs[0].Deployables, Edges: envs[0].Edges[3:]}}, "", nil, ""},
		{"outside the repository", naming.LocalPaths{FormulasTypeScript: "/elsewhere/formulas"}, envs, "", nil,
			"  - ci CI of stack lines-stack does not build the formula evaluator's package: the formula evaluator's package /elsewhere/formulas lies outside the repository\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log strings.Builder
			c := registry.GenerateContext{LoadDependency: load}
			c.Options.Paths = tc.paths
			c.Options.Log = &log
			var st registry.CIStack
			formulasOf(c, "lines-stack", &st, tc.envs, rel)
			if st.FormulasPackage != tc.pkg || !slices.Equal(st.FormulasTypeScript, tc.typeScript) {
				t.Errorf("formulasOf = %q, TypeScript %q; want %q, %q", st.FormulasPackage, st.FormulasTypeScript, tc.pkg, tc.typeScript)
			}
			if log.String() != tc.logged {
				t.Errorf("formulasOf logged %q, want %q", log.String(), tc.logged)
			}
			if st.RulesCheckout != "" || st.RulesGo != nil || st.RulesTypeScript != nil {
				t.Errorf("formulasOf set the behaviors' core's checkout: %+v", st)
			}
		})
	}
}
