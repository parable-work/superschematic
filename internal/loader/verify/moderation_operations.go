package verify

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/loader/moderationops"
	ir "github.com/parable-work/superschematic/ir"
)

// ModerationOperationsProblem is a refusal of a @moderationOperations set's own
// form (#931).
type ModerationOperationsProblem int

const (
	ModerationOperationsMember ModerationOperationsProblem = iota
	ModerationOperationsAuthenticated
	ModerationOperationsEncrypted
)

// ModerationOperationsMessage words a refusal of set's own form.
func ModerationOperationsMessage(set *ir.OperationSet, problem ModerationOperationsProblem) string {
	switch problem {
	case ModerationOperationsMember:
		return fmt.Sprintf("%s: a @moderationOperations class has no members: the loader adds the moderation report, queue, and act routes, and the generated server runs them (#931)", set.Name)
	case ModerationOperationsAuthenticated:
		return fmt.Sprintf("%s: a @moderationOperations class does not extend Authenticated: write @auth on the class (#931)", set.Name)
	case ModerationOperationsEncrypted:
		return fmt.Sprintf("%s: a @moderationOperations class is not Encrypted: its routes read plain JSON (#931)", set.Name)
	}
	return ""
}

// CheckModerationOperations runs the checks of @moderationOperations sets before
// moderationops.Expand fills them.
func CheckModerationOperations(schema *ir.Schema, in Input) *Result {
	r := &Result{}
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
			r.errorf("", "%s: @moderationOperations is only allowed in an API schema (this schema has kind %s)", set.Name, schema.Kind)
		}
		return
	}

	var planned []operationPlan
	seenTables := map[string]string{}
	db, _, hasDB := schema.Database()
	for i, set := range sets {
		failed := len(r.Errors)
		if set.Encrypted {
			r.errorf("", "%s", ModerationOperationsMessage(set, ModerationOperationsEncrypted))
		}
		for _, op := range set.Operations {
			if op.ModerationOperation == nil {
				r.errorf("", "%s", ModerationOperationsMessage(set, ModerationOperationsMember))
				break
			}
		}
		if set.Public {
			r.errorf("", "%s: @publicRoute on a @moderationOperations class would open moderation routes to anonymous callers (#931)", set.Name)
		}
		table := set.ModerationOperations.Table
		if prev, dup := seenTables[table]; dup {
			r.errorf("", "%s: @moderationOperations(%s) is already declared on %s (#931)", set.Name, table, prev)
		} else {
			seenTables[table] = set.Name
		}
		if len(r.Errors) > failed {
			continue
		}
		if !hasDB {
			r.errorf("", "%s: @moderationOperations(%s) requires a DB dependency declaring %s and @moderation tables (#931)", set.Name, table, table)
			continue
		}
		if !moderationTableImportedFrom(schema, set, db, r) || in.Database == nil {
			continue
		}
		if !moderationTablesPresent(set, in.Database, r) {
			continue
		}
		plan, err := moderationops.PlanSet(set, in.Database, in.registry(), i == 0)
		if err != nil {
			r.errorf("", "%s: @moderationOperations(%s): %v", set.Name, table, strings.TrimPrefix(err.Error(), "moderationops: "+set.Name+": "))
			continue
		}
		planned = append(planned, operationPlan{
			set: set, decorator: "@moderationOperations",
			types: plan.Types, enums: plan.Enums, operations: plan.Operations,
		})
	}
	checkAddedOperations(schema, planned, "move that route (#931)", r)
}

func moderationTableImportedFrom(schema *ir.Schema, set *ir.OperationSet, db string, r *Result) bool {
	table := set.ModerationOperations.Table
	from := ""
	for _, imp := range schema.Imports {
		for _, name := range imp.Types {
			if name != table {
				continue
			}
			service := imp.Package
			if i := strings.LastIndex(service, "/"); i >= 0 {
				service = service[i+1:]
			}
			if service == db {
				return true
			}
			if from == "" {
				from = service
			}
		}
	}
	if from == "" {
		r.errorf("", "%s: @moderationOperations names %s, which %s does not import; import it from %s, its database (#931)", set.Name, table, schema.Name, db)
		return false
	}
	r.errorf("", "%s: @moderationOperations names %s, which %s imports from %s, not from %s, its database (#931)", set.Name, table, schema.Name, from, db)
	return false
}

func moderationTablesPresent(set *ir.OperationSet, db *ir.Schema, r *Result) bool {
	table := set.ModerationOperations.Table
	td := db.Types[table]
	ok := true
	if td == nil {
		r.errorf("", "%s: @moderationOperations(%s): %s declares no table %s (#931)", set.Name, table, db.Name, table)
		ok = false
	} else if _, hasMod := td.ModerationConfig(); !hasMod {
		r.errorf("", "%s: @moderationOperations(%s): %s does not implement Moderation (#931)", set.Name, table, table)
		ok = false
	}
	var missing []string
	for _, part := range []string{ir.ModerationReports, ir.ModerationRestrictions, ir.ModerationAudit} {
		if db.ModerationTable(part) == nil {
			missing = append(missing, `@moderation("`+part+`")`)
		}
	}
	if len(missing) > 0 {
		r.errorf("", "%s: @moderationOperations(%s) needs %s in %s (#931)", set.Name, table, strings.Join(missing, ", "), db.Name)
		ok = false
	}
	return ok
}
