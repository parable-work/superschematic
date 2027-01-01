package verify

import (
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// OperationsProblem describes an invalid operation set class. The
// TypeScript reader and the verifier report the same diagnostic.
type OperationsProblem int

const (
	// OperationsMember is an authored member in a class the loader fills.
	OperationsMember OperationsProblem = iota
	// OperationsAuthenticated is an Authenticated base. Only the reader
	// sees it, as the IR keeps it on the operations alone.
	OperationsAuthenticated
	// OperationsEncrypted is an Encrypted base.
	OperationsEncrypted
)

// checkOperationClass also runs after expansion. Its own generated
// operations do not count as authored members.
func checkOperationClass(set *ir.OperationSet, message func(*ir.OperationSet, OperationsProblem) string, own func(*ir.FieldDef) bool, r *Result) {
	if set.Encrypted {
		r.errorf("", "%s", message(set, OperationsEncrypted))
	}
	for _, op := range set.Operations {
		if op != nil && !own(op) {
			r.errorf("", "%s", message(set, OperationsMember))
			break
		}
	}
}

// Every operation these sets add inherits the class's @publicRoute,
// which takes no service clause (ir.EffectiveServiceCallers).
func checkPublicOperationSet(set *ir.OperationSet, r *Result) {
	if !set.Public {
		return
	}
	switch {
	case set.Auth:
		r.errorf("", "%s: @publicRoute contradicts @auth on the class: a public route needs no caller", set.Name)
	case len(set.Permissions) > 0:
		r.errorf("", "%s: @publicRoute contradicts @requirePermission on the class: a public route needs no caller", set.Name)
	case set.ServiceCallers != nil:
		r.errorf("", "%s: @publicRoute contradicts @%s on the class: a public route needs no caller", set.Name, serviceClauseDecorator(set.ServiceCallers.Mode))
	}
}

// apiDatabase looks up the API's database once and reports each set or
// worker that cannot run without it. Name returns the class and its table.
func apiDatabase[T any](schema *ir.Schema, classes []T, decorator, feature string, name func(T) (string, string), r *Result) (string, bool) {
	if db, _, ok := schema.Database(); ok {
		return db, true
	}
	var deps int
	for _, dep := range schema.Dependencies {
		if dep.Kind == ir.SchemaKindDB {
			deps++
		}
	}
	for _, class := range classes {
		owner, table := name(class)
		if deps > 1 {
			r.errorf("", "%s: %s(%s) runs %s's %s on the API's database, and %s names %d DB dependencies and no authDb: set its authDb to the one that declares %s", owner, decorator, table, table, feature, schema.Name, deps, table)
		} else {
			r.errorf("", "%s: %s(%s) runs %s's %s on the API's database, and %s connects to none: set its authDb, or give it one DB dependency, the DB service that declares %s", owner, decorator, table, table, feature, schema.Name, table)
		}
	}
	return "", false
}

type importDiagnostic int

const (
	tableImport importDiagnostic = iota
	shareImport                  // Share and webhook sets name the last mismatched import.
	moderationImport
)

// importedFromDatabase checks the table a set or worker names against the
// API's database. Any import from that database suffices.
func importedFromDatabase(schema *ir.Schema, db, owner, decorator, table string, diagnostic importDiagnostic, r *Result) bool {
	from := importService(schema, table, db, diagnostic == shareImport)
	if from == db {
		return true
	}
	suffix := ""
	if diagnostic == moderationImport {
		suffix = " (#931)"
	}
	if from == "" {
		r.errorf("", "%s: %s names %s, which %s does not import; import it from %s, its database%s", owner, decorator, table, schema.Name, db, suffix)
	} else {
		if diagnostic == tableImport {
			suffix = " (its authDb, or its one DB dependency)"
		}
		r.errorf("", "%s: %s names %s, which %s imports from %s, not from %s, its database%s", owner, decorator, table, schema.Name, from, db, suffix)
	}
	return false
}

// importedFromService prefers an import from db, then the first service
// the schema imports typeName from. Without either, it returns "".
func importedFromService(schema *ir.Schema, typeName, db string) string {
	return importService(schema, typeName, db, false)
}

func importService(schema *ir.Schema, typeName, db string, last bool) string {
	from := ""
	for _, imp := range schema.Imports {
		if !slices.Contains(imp.Types, typeName) {
			continue
		}
		service := imp.Package[strings.LastIndex(imp.Package, "/")+1:]
		if service == db {
			return db
		}
		if from == "" || last {
			from = service
		}
	}
	return from
}
