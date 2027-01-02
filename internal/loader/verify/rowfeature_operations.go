package verify

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/loader/rowfeatureops"
	ir "github.com/parable-work/superschematic/ir"
)

// RowFeatureOperationsMessage words a refusal of set's own form.
func RowFeatureOperationsMessage(set *ir.OperationSet, problem OperationsProblem) string {
	switch problem {
	case OperationsMember:
		typeName := ""
		if set.RowFeatureOperations != nil {
			typeName = set.RowFeatureOperations.Type
		}
		return fmt.Sprintf("%s: a @rowFeatureOperations class has no members: the loader adds one operation for each operation of %s's references and files the set serves, and the generated server runs it; an operation that needs code of the project's own is a method of another class, which calls the database's references and attachments", set.Name, typeName)
	case OperationsAuthenticated:
		return fmt.Sprintf("%s: a @rowFeatureOperations class does not extend Authenticated: write @auth on the class", set.Name)
	case OperationsEncrypted:
		return fmt.Sprintf("%s: a @rowFeatureOperations class is not Encrypted: its routes' bodies are references and files, which the generated handlers read as plain JSON", set.Name)
	}
	return ""
}

// CheckRowFeatureOperations runs the checks of the API's
// @rowFeatureOperations sets alone (checkRowFeatureOperations), which Run
// runs among the rest. The loader runs it before it fills the sets
// (rowfeatureops.Expand), which it runs before Run, so the operations it
// adds meet every check an authored operation meets.
func CheckRowFeatureOperations(schema *ir.Schema, in Input) *Result {
	r := newResult(in)
	checkRowFeatureOperations(schema, in, r)
	return r
}

// checkRowFeatureOperations validates the API's @rowFeatureOperations sets
// (#723), before the loader fills them: each set's own form and options;
// the API's database (in.Database) and the table the set names, which
// offers each operation the options list and at least one; the bucket the
// file operations read; one set per table; and the names, routes and MCP
// handles the expansion adds. Run runs it again after the expansion,
// which it does not refuse: an operation the expansion added is the set's
// own, and a name whose definition it added is its own.
func checkRowFeatureOperations(schema *ir.Schema, in Input, r *Result) {
	var sets []*ir.OperationSet
	for _, set := range schema.OperationSets {
		if set.IsRowFeatureOperations() {
			sets = append(sets, set)
		}
	}
	if len(sets) == 0 {
		return
	}
	if schema.Kind != ir.SchemaKindAPI {
		for _, set := range sets {
			r.errorOn(set.Name, "", "%s: @rowFeatureOperations is only allowed in an API schema (this schema has kind %s)", set.Name, schema.Kind)
		}
		return
	}
	var formed []*ir.OperationSet
	for _, set := range sets {
		failed := len(r.Errors)
		checkOperationClass(set, RowFeatureOperationsMessage, func(op *ir.FieldDef) bool {
			return op.RowFeatureOperation != nil
		}, r)
		checkPublicOperationSet(set, r)
		checkRowFeatureOptions(set, r)
		if len(r.Errors) == failed {
			formed = append(formed, set)
		}
	}
	if len(formed) == 0 {
		return
	}
	db, ok := apiDatabase(schema, formed, "@rowFeatureOperations", "references and files", func(set *ir.OperationSet) (string, string) {
		return set.Name, set.RowFeatureOperations.Type
	}, r)
	if !ok {
		return
	}
	reg := in.registry()
	served := map[string]*ir.OperationSet{}
	var planned []operationPlan
	for _, set := range formed {
		typeName := set.RowFeatureOperations.Type
		if !importedFromDatabase(schema, db, set.Name, "@rowFeatureOperations", typeName, tableImport, r) {
			continue
		}
		if in.Database == nil {
			// The loader reads the database for an API with such a set;
			// without it, the table cannot be checked.
			continue
		}
		if !rowFeatureTable(set, in.Database, r) {
			continue
		}
		if other := served[typeName]; other != nil {
			r.errorOn(set.Name, "", "%s: @rowFeatureOperations names %s, which %s names too: an API serves a table's references and files from one set", set.Name, typeName, other.Name)
			continue
		}
		served[typeName] = set
		if !rowFeatureBucket(schema, set, in.Database, r) {
			continue
		}
		plan, err := rowfeatureops.PlanSet(set, schema, in.Database, reg)
		if err != nil {
			r.errorOn(set.Name, "", "%s: @rowFeatureOperations(%s): %v", set.Name, typeName, strings.TrimPrefix(err.Error(), "rowfeatureops: "+set.Name+": "))
			continue
		}
		planned = append(planned, operationPlan{set: set, decorator: "@rowFeatureOperations(" + typeName + ")", Plan: plan.Expansion()})
	}
	checkOrderedOperations(schema, planned, ir.OriginRowFeatures, (*ir.OperationSet).IsRowFeatureOperations, r)
}

// checkRowFeatureOptions refuses what a set's options cannot say: an
// operation that is none of the set's, one listed twice, and a permission
// list for an operation the set does not serve, an empty one, or one
// beside @publicRoute.
func checkRowFeatureOptions(set *ir.OperationSet, r *Result) {
	cfg := set.RowFeatureOperations
	known := strings.Join(ir.RowFeatureOperationNames, ", ")
	seen := map[string]bool{}
	for _, name := range cfg.Operations {
		switch {
		case !slices.Contains(ir.RowFeatureOperationNames, name):
			r.errorOn(set.Name, "", "%s: @rowFeatureOperations lists the operation %q, which is none of a table's references and files: its operations are %s", set.Name, name, known)
		case seen[name]:
			r.errorOn(set.Name, "", "%s: @rowFeatureOperations lists the operation %s twice", set.Name, name)
		}
		seen[name] = true
	}
	operations := slices.Sorted(maps.Keys(cfg.Permissions))
	for _, name := range operations {
		switch {
		case !slices.Contains(ir.RowFeatureOperationNames, name):
			r.errorOn(set.Name, "", "%s: @rowFeatureOperations names permissions for %q, which is none of its operations: they are %s", set.Name, name, known)
		case !cfg.Serves(name):
			r.errorOn(set.Name, "", "%s: @rowFeatureOperations names permissions for %s, which the set does not serve: its operations lists %s", set.Name, name, strings.Join(cfg.Operations, ", "))
		case len(cfg.Permissions[name]) == 0 || slices.Contains(cfg.Permissions[name], ""):
			r.errorOn(set.Name, "", "%s: @rowFeatureOperations names no permission for %s: permissions.%s lists the permissions the operation needs, at least one", set.Name, name, name)
		case set.Public:
			r.errorOn(set.Name, "", "%s: @rowFeatureOperations names permissions for %s, and @publicRoute on the class opens every route it serves: a public route needs no caller", set.Name, name)
		}
	}
}

// rowFeatureTable reports whether the type set names is a table of db
// that offers each operation the set's options list, and at least one:
// keyed by one field that is not named as a file's path parameter. It
// refuses the set when it is not.
func rowFeatureTable(set *ir.OperationSet, db *ir.Schema, r *Result) bool {
	cfg := set.RowFeatureOperations
	typeName := cfg.Type
	td := db.Types[typeName]
	switch {
	case td == nil:
		r.errorOn(set.Name, "", "%s: @rowFeatureOperations names %s, which %s does not declare", set.Name, typeName, db.Name)
		return false
	case td.Role != ir.RoleDBTable || td.JsonField:
		r.errorOn(set.Name, "", "%s: @rowFeatureOperations names %s, which is not a table of %s: a set serves a table marked @references or @attachments, or one a reference may point at (D154)", set.Name, typeName, db.Name)
		return false
	}
	var keys []string
	for _, fd := range td.Fields {
		if fd != nil && fd.Key {
			keys = append(keys, fd.Name)
		}
	}
	switch {
	case len(keys) == 0:
		r.errorOn(set.Name, "", "%s: @rowFeatureOperations names %s, which has no @key field: its operations' routes address a row by its key", set.Name, typeName)
		return false
	case len(keys) > 1:
		r.errorOn(set.Name, "", "%s: @rowFeatureOperations names %s, whose key is %d fields (%s): its operations' routes address a row by one", set.Name, typeName, len(keys), strings.Join(keys, ", "))
		return false
	case keys[0] == ir.RowFeatureFileParam:
		r.errorOn(set.Name, "", "%s: @rowFeatureOperations names %s, whose key field is named %s, as the path parameter of a file's routes is: rename the key, or serve its files from code of the project's own", set.Name, typeName, keys[0])
		return false
	}
	offered := 0
	for _, op := range ir.RowFeatureOperationNames {
		if rowfeatureops.Offers(db, td, op) {
			offered++
		}
	}
	if offered == 0 {
		r.errorOn(set.Name, "", "%s: @rowFeatureOperations names %s, which keeps no references (@references), holds no files (@attachments), tells nobody of a mention (@mentions), is shared at no level (its @audience's levels) and is no table a reference may point at: mark it @references or @attachments (D154)", set.Name, typeName)
		return false
	}
	ok := true
	for _, op := range cfg.Operations {
		if slices.Contains(ir.RowFeatureOperationNames, op) && !rowfeatureops.Offers(db, td, op) {
			why := map[string]string{
				ir.RowFeatureReferences:  "which keeps no references: mark it @references",
				ir.RowFeatureBacklinks:   "which no reference may point at: a target is a plain table of one key, of a database one of whose tables is marked @references or keeps a conversation (Comments)",
				ir.RowFeatureAttachments: "which holds no files: mark it @attachments",
				ir.RowFeatureMentions:    "whose documents mention nobody: mark it @mentions",
				ir.RowFeatureAccess:      "whose rows are shared at no level, so whoever reads one may write it: give its @audience levels",
			}[ir.RowFeatureOf(op)]
			r.errorOn(set.Name, "", "%s: @rowFeatureOperations lists %s, and %s is a table %s (D154)", set.Name, op, typeName, why)
			ok = false
		}
	}
	return ok
}

// rowFeatureBucket reports whether a set that serves a file operation
// reads a bucket the API lists: the one its options name, or the API's
// one bucket. It refuses the set when it does not, and a bucket named for
// a set that serves none.
func rowFeatureBucket(schema *ir.Schema, set *ir.OperationSet, db *ir.Schema, r *Result) bool {
	cfg := set.RowFeatureOperations
	td := db.Types[cfg.Type]
	files := false
	for _, op := range ir.RowFeatureOperationNames {
		if ir.RowFeatureOperationTakesBucket(op) && cfg.Serves(op) && rowfeatureops.Offers(db, td, op) {
			files = true
		}
	}
	var listed []string
	for _, b := range schema.Buckets {
		listed = append(listed, b.Name)
	}
	switch {
	case cfg.Bucket != "" && !slices.Contains(listed, cfg.Bucket):
		if len(listed) == 0 {
			r.errorOn(set.Name, "", "%s: @rowFeatureOperations names the bucket %s, and %s lists no bucket: add it to the API's buckets", set.Name, cfg.Bucket, schema.Name)
		} else {
			r.errorOn(set.Name, "", "%s: @rowFeatureOperations names the bucket %s, which is none of %s's buckets (%s)", set.Name, cfg.Bucket, schema.Name, strings.Join(listed, ", "))
		}
		return false
	case !files && cfg.Bucket != "":
		r.errorOn(set.Name, "", "%s: @rowFeatureOperations names the bucket %s, and the set serves no operation that reads one: take bucket off its options", set.Name, cfg.Bucket)
		return false
	case files && cfg.Bucket == "" && len(listed) == 0:
		r.errorOn(set.Name, "", "%s: @rowFeatureOperations(%s) serves %s's files, which an upload puts in a bucket, and %s lists none: add the Bucket service that holds them to the API's buckets", set.Name, cfg.Type, cfg.Type, schema.Name)
		return false
	case files && cfg.Bucket == "" && len(listed) > 1:
		r.errorOn(set.Name, "", "%s: @rowFeatureOperations(%s) serves %s's files, and %s lists %d buckets (%s): name the one that holds them, { bucket: %q }", set.Name, cfg.Type, cfg.Type, schema.Name, len(listed), strings.Join(listed, ", "), listed[0])
		return false
	}
	return true
}
