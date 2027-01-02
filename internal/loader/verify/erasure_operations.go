package verify

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/loader/erasureops"
	ir "github.com/parable-work/superschematic/ir"
)

// ErasureOperationsMessage words a refusal of set's own form.
func ErasureOperationsMessage(set *ir.OperationSet, problem OperationsProblem) string {
	switch problem {
	case OperationsMember:
		return fmt.Sprintf("%s: an @erasureOperations class has no members: the loader adds the erasure routes; leave the class empty", set.Name)
	case OperationsAuthenticated:
		return fmt.Sprintf("%s: an @erasureOperations class does not extend Authenticated: its routes require authentication already", set.Name)
	case OperationsEncrypted:
		return fmt.Sprintf("%s: an @erasureOperations class cannot be Encrypted", set.Name)
	}
	return ""
}

// CheckErasureOperations runs the @erasureOperations checks alone so the
// loader can verify before erasureops.Expand adds the operations and types.
func CheckErasureOperations(schema *ir.Schema, in Input) *Result {
	r := newResult(in)
	checkErasureOperations(schema, in, r)
	return r
}

func checkErasureOperations(schema *ir.Schema, in Input, r *Result) {
	if schema == nil {
		return
	}
	var planned []operationPlan
	seenRoots := map[string]string{}
	for _, set := range schema.OperationSets {
		if set == nil || !set.IsErasureOperations() {
			continue
		}
		if schema.Kind != ir.SchemaKindAPI {
			r.errorOn(set.Name, "", "%s: @erasureOperations is only allowed in an API schema (this schema has kind %s)", set.Name, schema.Kind)
			continue
		}
		if set.Public {
			r.errorOn(set.Name, "", "%s: @publicRoute on an @erasureOperations class would expose cross-store erasure routes without authentication", set.Name)
		}
		checkOperationClass(set, ErasureOperationsMessage, func(op *ir.FieldDef) bool {
			return op.Origin == ir.OriginErasure
		}, r)
		rootName := set.ErasureOperations.Root
		if prev, dup := seenRoots[rootName]; dup {
			r.errorOn(set.Name, "", "%s: @erasureOperations(%s) is already declared on %s", set.Name, rootName, prev)
			continue
		}
		seenRoots[rootName] = set.Name

		if in.Database == nil {
			r.errorOn(set.Name, "", "%s: @erasureOperations(%s) serves erasures of the API's database, and %s connects to none: set its authDb or give it one DB dependency", set.Name, rootName, schema.Name)
			continue
		}
		root := in.Database.Types[rootName]
		if root == nil || root.ErasureRoot == nil {
			r.errorOn(set.Name, "", "%s: @erasureOperations(%s): %s declares no @erasureRoot table %s", set.Name, rootName, in.Database.Name, rootName)
			continue
		}
		for _, part := range ir.ErasureParts {
			if in.Database.ErasurePart(part) == nil {
				r.errorOn(set.Name, "", "%s: @erasureOperations(%s): database %s is missing @erasure(%q)", set.Name, rootName, in.Database.Name, part)
			}
		}
		for _, perm := range set.Permissions {
			if !identityPermission.MatchString(perm) {
				r.errorOn(set.Name, "", "%s: @erasureOperations names invalid permission %q", set.Name, perm)
			}
		}
		plan, err := erasureops.PlanSet(set, in.Database, in.registry())
		if err != nil {
			r.errorOn(set.Name, "", "%s: @erasureOperations: %v", set.Name, err)
			continue
		}
		planned = append(planned, operationPlan{
			set: set, decorator: "@erasureOperations", Plan: plan.Expansion(),
		})
	}
	checkAddedOperations(schema, planned, "move that route (#926)", r)
}
