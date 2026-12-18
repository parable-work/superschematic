package verify

import (
	"encoding/json"
	"fmt"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// orderedBehavior is the name of the core's Ordered, which a table carries
// on a field (#1316).
const orderedBehavior = "Ordered"

// checkOrderedConfig holds the config of an Ordered use on a field of the
// table td to the table (#1316): within names an own field or a to-one
// relation of td, in the core's words
// (superschematic_rules_behaviors::ordered). What only the IR shows is the
// build's: a within that holds a list, a map or JSON, which no one group is
// told by, and one
// that is Secret<T>, whose value would name a row of the use's ends. The
// problem is `type <T>: field <f>: behavior Ordered config: <reason>`. A
// config the configSchema refuses is reported by checkTypeBehaviors and
// left alone here.
func checkOrderedConfig(schema *ir.Schema, td *ir.TypeDef, ref ir.BehaviorRef, r *Result) {
	var config struct {
		Within *string `json:"within"`
	}
	if len(ref.Config) == 0 || json.Unmarshal(ref.Config, &config) != nil || config.Within == nil {
		return
	}
	if why := orderedProblem(schema, td, *config.Within); why != "" {
		r.errorf(td.Owner, "type %s: field %s: behavior %s config: %s", td.Name, ref.Field, ref.Name, why)
	}
}

// orderedProblem is the problem of a table's Ordered within, or "".
func orderedProblem(schema *ir.Schema, td *ir.TypeDef, within string) string {
	for _, fd := range td.Fields {
		if fd == nil || fd.Owned() || fd.Name != within {
			continue
		}
		if fd.TypeRef.IsArray || fd.TypeRef.IsMap || fd.TypeRef.Name == "Generic.JSON" {
			return fmt.Sprintf("within %s holds a list, a map or JSON, which no one group is told by", within)
		}
		if fd.Secret {
			return fmt.Sprintf("within %s is secret: a group is named by what it holds, and a secret is in no table but its own", within)
		}
		if sqlutil.IsTableRelation(schema, fd) {
			return ""
		}
	}
	for _, column := range behaviorlayout.SpecFields(schema, td) {
		if column.Field != within {
			continue
		}
		if column.List || column.Type == "Generic.JSON" {
			return fmt.Sprintf("within %s holds a list, a map or JSON, which no one group is told by", within)
		}
		return ""
	}
	return fmt.Sprintf("within %s is no own field and no to-one relation of %s, so its rows have no group to be ordered in", within, td.Name)
}
