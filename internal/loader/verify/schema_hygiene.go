package verify

import (
	"maps"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// checkSchemaHygiene emits non-blocking warnings for common schema authoring
// anti-patterns where the framework already provides a narrower built-in
// scalar or a safer declaration:
//   - integer fields/arguments bounded to [1, 65535] that can use Network.Port
//   - Generic.Int64 byte-size fields (*SizeBytes / *_size_bytes) that can use File.SizeBytes
//   - string SHA-256 hex digest fields that can use Crypto.SHA256
//   - Generic.Int64 duration-in-seconds / milliseconds fields (*Seconds / *Milliseconds)
//     that can use Temporal.Seconds / Temporal.Milliseconds with Validate bounds
//   - unkeyed explicit @subscribable watches on path-parameterized GET operations
func checkSchemaHygiene(schema *ir.Schema, in Input, r *Result) {
	if schema == nil {
		return
	}
	scalars := in.registry().Scalars()

	for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
		td := schema.Types[name]
		if !isAuthoredHygieneTarget(td) {
			continue
		}
		for _, f := range td.Fields {
			if f == nil || f.InheritedFrom != "" {
				continue
			}
			checkFieldScalarHygiene(td.Owner, td.Name+"."+f.Name, f.Name, f.TypeRef, f.ValueRules, scalars, r)
		}
	}

	if schema.Kind != ir.SchemaKindAPI {
		return
	}
	for _, set := range schema.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op == nil {
				continue
			}
			owner := set.Name + "." + op.Name
			for _, arg := range op.Arguments {
				if arg == nil {
					continue
				}
				checkPortRangeHygiene("", owner+"."+arg.Name, owner+"("+arg.Name+")", arg.TypeRef, arg.ValueRules, scalars, r)
			}
			checkSubscribableWatchHygiene(owner, op, r)
		}
	}
}

func isAuthoredHygieneTarget(td *ir.TypeDef) bool {
	if td == nil {
		return false
	}
	if td.Origin != "" || td.Source != nil || td.Projection != nil {
		return false
	}
	if td.BehaviorTable != nil || td.BehaviorQueue != nil || td.DecisionReceipt != nil ||
		td.AccessGrants != nil || td.AccessLog != nil || td.TeamMembers != nil ||
		td.ShareLinks != nil || td.Invitations != nil ||
		td.TenantMembers != nil || td.IdempotencyKeys != nil {
		return false
	}
	return true
}

func hasScalar(scalars registry.ScalarCatalog, name string) bool {
	if scalars == nil {
		return false
	}
	_, ok := scalars.Scalar(name)
	return ok
}

func checkFieldScalarHygiene(file, subject, fieldName string, ref ir.TypeRef, rules ir.ValueRules, scalars registry.ScalarCatalog, r *Result) {
	if checkPortRangeHygiene(file, subject, subject, ref, rules, scalars, r) {
		return
	}
	if ref.IsMap {
		return
	}
	switch ref.Name {
	case "Generic.Int64":
		switch {
		case isByteSizeFieldName(fieldName) && hasScalar(scalars, "File.SizeBytes"):
			r.warnOn(subject, file, "%s: uses Generic.Int64 for a byte size; consider the built-in scalar File.SizeBytes (non-negative BIGINT, composable with Validate for upper bounds)", subject)
		case isMillisecondsFieldName(fieldName) && hasScalar(scalars, "Temporal.Milliseconds"):
			r.warnOn(subject, file, "%s: uses Generic.Int64 for a duration in milliseconds; consider Temporal.Milliseconds paired with Validate<Temporal.Milliseconds, { min, max }>", subject)
		case isSecondsFieldName(fieldName) && hasScalar(scalars, "Temporal.Seconds"):
			r.warnOn(subject, file, "%s: uses Generic.Int64 for a duration in seconds; consider Temporal.Seconds paired with Validate<Temporal.Seconds, { min, max }>", subject)
		}
	case "string":
		if hasScalar(scalars, "Crypto.SHA256") && isBareSHA256Field(fieldName, rules.ValidatePattern) {
			r.warnOn(subject, file, `%s: uses string for a SHA-256 hex digest; consider the built-in scalar Crypto.SHA256 (exact 64 lowercase hex characters; keep Validate with a pattern if a "sha256:" prefix is required)`, subject)
		}
	}
}

func checkPortRangeHygiene(file, path, subject string, ref ir.TypeRef, rules ir.ValueRules, scalars registry.ScalarCatalog, r *Result) bool {
	if ref.Name != "Generic.Int64" && ref.Name != "number" {
		return false
	}
	if rules.ValidateMin == nil || rules.ValidateMax == nil {
		return false
	}
	if *rules.ValidateMin == 1 && *rules.ValidateMax == 65535 && hasScalar(scalars, "Network.Port") {
		r.warnOn(path, file, "%s: uses %s with min: 1 and max: 65535; prefer the built-in scalar Network.Port", subject, ref.Name)
		return true
	}
	return false
}

func isByteSizeFieldName(name string) bool {
	return name == "sizeBytes" || name == "size_bytes" ||
		strings.HasSuffix(name, "SizeBytes") || strings.HasSuffix(name, "_size_bytes")
}

func isSecondsFieldName(name string) bool {
	return name == "seconds" || strings.HasSuffix(name, "Seconds") || strings.HasSuffix(name, "_seconds")
}

func isMillisecondsFieldName(name string) bool {
	return name == "milliseconds" || strings.HasSuffix(name, "Milliseconds") || strings.HasSuffix(name, "_milliseconds")
}

func isBareSHA256Field(fieldName, pattern string) bool {
	lowerPattern := strings.ToLower(strings.TrimSpace(pattern))
	if lowerPattern == "^[0-9a-f]{64}$" || lowerPattern == "^[a-f0-9]{64}$" {
		return true
	}
	// A pattern carrying ":" (e.g. "^sha256:[0-9a-f]{64}$") intentionally
	// requires a prefix that Crypto.SHA256 rejects.
	if strings.Contains(pattern, ":") {
		return false
	}
	lowerName := strings.ToLower(fieldName)
	return lowerName == "sha256" || strings.HasSuffix(lowerName, "sha256")
}

func checkSubscribableWatchHygiene(owner string, op *ir.FieldDef, r *Result) {
	sub := op.Subscribable
	if sub == nil || op.TableOperation != nil || len(sub.Watches) == 0 {
		return
	}
	if !strings.Contains(op.RestPath, "{") {
		return
	}
	keyed := make(map[string]bool, len(sub.WatchKeys))
	for _, wk := range sub.WatchKeys {
		if wk.Key != "" || len(wk.By) > 0 {
			keyed[wk.Table] = true
		}
	}
	for _, table := range sub.Watches {
		if keyed[table] {
			continue
		}
		r.warnOn(owner, "", `%s: @subscribable watches %s without key or by on parameterized path %q; every write to %s wakes every open stream—narrow it with { table: %s, key: "<param>" } or { table: %s, by: { <field>: "<param>" } } (paired with @notifyChanges({ by }) on %s) when the stream is scoped to a path parameter`, owner, table, op.RestPath, table, table, table, table)
	}
}
