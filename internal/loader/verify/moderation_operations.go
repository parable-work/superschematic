package verify

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/loader/moderationops"
	ir "github.com/parable-work/superschematic/ir"
)

// ModerationOperationsMessage words a refusal of set's own form.
func ModerationOperationsMessage(set *ir.OperationSet, problem OperationsProblem) string {
	switch problem {
	case OperationsMember:
		return fmt.Sprintf("%s: a @moderationOperations class has no members: the loader adds the moderation report, queue, and act routes, and the generated server runs them (#931)", set.Name)
	case OperationsAuthenticated:
		return fmt.Sprintf("%s: a @moderationOperations class does not extend Authenticated: write @auth on the class (#931)", set.Name)
	case OperationsEncrypted:
		return fmt.Sprintf("%s: a @moderationOperations class is not Encrypted: its routes read plain JSON (#931)", set.Name)
	}
	return ""
}

// CheckModerationOperations runs the checks of @moderationOperations sets before
// moderationops.Expand fills them.
func CheckModerationOperations(schema *ir.Schema, in Input) *Result {
	r := newResult(in)
	checkModerationOperations(schema, in, r)
	return r
}

func checkModerationOperations(schema *ir.Schema, in Input, r *Result) {
	var sets []*ir.OperationSet
	for _, set := range schema.OperationSets {
		if set.IsModerationOperations() {
			sets = append(sets, set)
		}
	}
	if len(sets) == 0 {
		return
	}
	if schema.Kind != ir.SchemaKindAPI {
		for _, set := range sets {
			r.errorOn(set.Name, "", "%s: @moderationOperations is only allowed in an API schema (this schema has kind %s)", set.Name, schema.Kind)
		}
		return
	}

	var planned []operationPlan
	seenTables := map[string]string{}
	db, _, hasDB := schema.Database()
	for i, set := range sets {
		failed := len(r.Errors)
		checkOperationClass(set, ModerationOperationsMessage, func(op *ir.FieldDef) bool {
			return op.ModerationOperation != nil
		}, r)
		if set.Public {
			r.errorOn(set.Name, "", "%s: @publicRoute on a @moderationOperations class would open moderation routes to anonymous callers (#931)", set.Name)
		}
		table := set.ModerationOperations.Table
		if prev, dup := seenTables[table]; dup {
			r.errorOn(set.Name, "", "%s: @moderationOperations(%s) is already declared on %s (#931)", set.Name, table, prev)
		} else {
			seenTables[table] = set.Name
		}
		if len(r.Errors) > failed {
			continue
		}
		if !hasDB {
			r.errorOn(set.Name, "", "%s: @moderationOperations(%s) requires a DB dependency declaring %s and @moderation tables (#931)", set.Name, table, table)
			continue
		}
		if !importedFromDatabase(schema, db, set.Name, "@moderationOperations", table, moderationImport, r) || in.Database == nil {
			continue
		}
		if !moderationTablesPresent(set, in.Database, r) {
			continue
		}
		plan, err := moderationops.PlanSet(set, in.Database, in.registry(), i == 0)
		if err != nil {
			r.errorOn(set.Name, "", "%s: @moderationOperations(%s): %v", set.Name, table, strings.TrimPrefix(err.Error(), "moderationops: "+set.Name+": "))
			continue
		}
		planned = append(planned, operationPlan{
			set: set, decorator: "@moderationOperations", Plan: plan.Expansion(),
		})
	}
	checkAddedOperations(schema, planned, "move that route (#931)", r)
}

func moderationTablesPresent(set *ir.OperationSet, db *ir.Schema, r *Result) bool {
	table := set.ModerationOperations.Table
	td := db.Types[table]
	ok := true
	if td == nil {
		r.errorOn(set.Name, "", "%s: @moderationOperations(%s): %s declares no table %s (#931)", set.Name, table, db.Name, table)
		ok = false
	} else if _, hasMod := td.ModerationConfig(); !hasMod {
		r.errorOn(set.Name, "", "%s: @moderationOperations(%s): %s does not implement Moderation (#931)", set.Name, table, table)
		ok = false
	}
	var missing []string
	for _, part := range []string{ir.ModerationReports, ir.ModerationRestrictions, ir.ModerationAudit} {
		if db.ModerationTable(part) == nil {
			missing = append(missing, `@moderation("`+part+`")`)
		}
	}
	if len(missing) > 0 {
		r.errorOn(set.Name, "", "%s: @moderationOperations(%s) needs %s in %s (#931)", set.Name, table, strings.Join(missing, ", "), db.Name)
		ok = false
	}
	return ok
}
