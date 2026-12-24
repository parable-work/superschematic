package registry

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// tableOperationDecorator is @tableOperation() from @superschematic/api,
// on an operation of an API schema (D106): it writes
// FieldDef.TableOperation, once per operation. The method's HTTP method
// and shape say what the operation does and its views which table it
// reads or writes, and the loader fills both in
// (verify.CheckTableOperations). Its one argument, when written, holds the
// row rule (D108) — `{ by: [...], overridePermission? }` — and/or the
// member-list mutation options (#814) — `{ member, of?, max? }`; batch
// (#819) adds a batch route beside an update's or a delete's, and export
// (#820) a stream of every row beside a list's; deleted (#1360) makes a
// list one of the soft-deleted rows. The loader holds each
// member to the table and to the method.
func tableOperationDecorator() DecoratorSpec {
	return DecoratorSpec{
		Name: "tableOperation", Packages: []string{pkgAPI}, Target: TargetOperation,
		Kinds: []string{string(ir.SchemaKindAPI)},
		Apply: func(n Node, args []any, _ Site) error {
			if n.Field.TableOperation != nil {
				return fmt.Errorf("operation %s has more than one @tableOperation decorator", n.Field.Name)
			}
			operation := &ir.TableOperation{}
			switch len(args) {
			case 0:
			case 1:
				rule, ok := args[0].(map[string]any)
				if !ok {
					return ArgErrorf(0, "@tableOperation takes no argument, or its options, { by?: [...], overridePermission?, member?, of?, max?, batch?, export?, deleted? }")
				}
				for _, key := range slices.Sorted(maps.Keys(rule)) {
					value := rule[key]
					switch key {
					case "by":
						list, ok := value.([]any)
						if !ok || len(list) == 0 {
							return ArgErrorf(0, "@tableOperation: by lists the row's members that name who may reach it, at least one")
						}
						for _, entry := range list {
							member, ok := entry.(string)
							if !ok || member == "" {
								return ArgErrorf(0, "@tableOperation: by lists members of the row by name, such as \"assigneeId\" or \"createdBy\"")
							}
							if slices.Contains(operation.By, member) {
								return ArgErrorf(0, "@tableOperation: by names %s twice", member)
							}
							operation.By = append(operation.By, member)
						}
					case "overridePermission":
						permission, ok := value.(string)
						if !ok || permission == "" {
							return ArgErrorf(0, "@tableOperation: overridePermission names one permission, whose holder reaches every row")
						}
						operation.OverridePermission = permission
					case "member":
						member, ok := value.(string)
						if !ok || strings.TrimSpace(member) == "" {
							return ArgErrorf(0, "@tableOperation: member names the table's ID-list column to add to or remove from, such as \"watchers\"")
						}
						operation.Member = member
					case "of":
						of, ok := value.(string)
						if !ok || of != ir.TableOperationOfCaller {
							return ArgErrorf(0, "@tableOperation: of must be %q", ir.TableOperationOfCaller)
						}
						operation.Of = of
					case "max":
						limit, ok := wholeNumber(value)
						if !ok || limit <= 0 {
							return ArgErrorf(0, "@tableOperation: max must be a positive whole number")
						}
						operation.Max = limit
					case "batch":
						batch, err := batchConfig("@tableOperation: batch", value)
						if err != nil {
							return ArgErrorf(0, "%s", err)
						}
						operation.Batch = batch
					case "export":
						export, ok := value.(bool)
						if !ok || !export {
							return ArgErrorf(0, "@tableOperation: export is true, or left out")
						}
						operation.Export = true
					case "deleted":
						deleted, ok := value.(bool)
						if !ok || !deleted {
							return ArgErrorf(0, "@tableOperation: deleted is true, or left out")
						}
						operation.Deleted = true
					default:
						return ArgErrorf(0, "@tableOperation takes by, overridePermission, member, of, max, batch, export and deleted, not %s: the method's HTTP method says what it does, and its @source views which table it reads or writes", key)
					}
				}
				if operation.OverridePermission != "" && len(operation.By) == 0 {
					return ArgErrorf(0, "@tableOperation: overridePermission lifts a row rule, and the operation has none: name the row's members in by")
				}
				if operation.Of != "" && operation.Member == "" {
					return ArgErrorf(0, "@tableOperation: of applies to a member-list operation, and member is not set")
				}
				if operation.Max > 0 && operation.Member == "" {
					return ArgErrorf(0, "@tableOperation: max applies to a member-list operation, and member is not set")
				}
			default:
				return fmt.Errorf("@tableOperation takes one argument, its options, and this has %d", len(args))
			}
			n.Field.TableOperation = operation
			return nil
		},
	}
}

// batchConfig reads a batch option (#819), true or { max }, for option,
// the words a refusal names it by.
func batchConfig(option string, value any) (*ir.BatchConfig, error) {
	refused := fmt.Errorf("%s is true, for at most %d rows a request, or { max }, a whole number of rows from 1 to %d", option, ir.DefaultBatchRows, ir.MaxBatchRows)
	switch v := value.(type) {
	case bool:
		if !v {
			return nil, refused
		}
		return &ir.BatchConfig{}, nil
	case map[string]any:
		if len(v) == 0 {
			return &ir.BatchConfig{}, nil
		}
		limit, ok := wholeNumber(v["max"])
		if len(v) != 1 || !ok || limit < 1 || limit > ir.MaxBatchRows {
			return nil, refused
		}
		return &ir.BatchConfig{Max: limit}, nil
	}
	return nil, refused
}
