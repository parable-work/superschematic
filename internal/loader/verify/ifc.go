package verify

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// checkIFC verifies schema-level @classificationPolicy declarations,
// table-level @classification bindings, and IFC-related @agents defaults (#924).
func checkIFC(schema *ir.Schema, r *Result) {
	if len(schema.ClassificationPolicies) > 0 && schema.Kind != ir.SchemaKindDB {
		r.errorf("", "@classificationPolicy is only allowed in DB schemas, and %s is a %s service (#924)", schema.Name, schema.Kind)
		return
	}
	seenNames := map[string]bool{}
	seenClasses := map[string]bool{}
	for _, policy := range schema.ClassificationPolicies {
		if policy == nil {
			continue
		}
		if strings.TrimSpace(policy.Name) == "" {
			r.errorf("", "@classificationPolicy requires a non-empty policy name (#924)")
			continue
		}
		if seenNames[policy.Name] {
			r.errorf("", "@classificationPolicy %q is declared more than once (#924)", policy.Name)
		}
		seenNames[policy.Name] = true
		if policy.ClassName != "" {
			if seenClasses[policy.ClassName] {
				r.errorf("", "@classificationPolicy class %s is declared more than once (#924)", policy.ClassName)
			}
			seenClasses[policy.ClassName] = true
		}
		if len(policy.Levels) == 0 {
			r.errorf("", "@classificationPolicy %q must declare at least one level (#924)", policy.Name)
			continue
		}
		seenLevels := map[string]bool{}
		for _, lvl := range policy.Levels {
			if strings.TrimSpace(lvl) == "" {
				r.errorf("", "@classificationPolicy %q contains an empty level name (#924)", policy.Name)
				continue
			}
			if seenLevels[lvl] {
				r.errorf("", "@classificationPolicy %q lists level %q more than once (#924)", policy.Name, lvl)
				continue
			}
			seenLevels[lvl] = true
		}
	}

	var bases map[string]bool
	for _, td := range schema.ClassificationTables() {
		if bases == nil {
			bases = codegen.BaseTypeNames(schema)
		}
		checkTableClassification(schema, td, bases, r)
	}

	// Validate optional default value of ifcMode on @agents("definitions").
	if defs := schema.AgentsTable(ir.AgentDefinitions); defs != nil {
		if fd := fieldNamed(defs, "ifcMode"); fd != nil && fd.Default != nil {
			if mode := strings.TrimSpace(*fd.Default); mode != "" && !ir.IsIfcMode(mode) {
				r.errorf(defs.Owner, `@agents("definitions") on %s: ifcMode default %q is none of %v (#924)`, defs.Name, mode, ir.IfcModes)
			}
		}
	}
}

func checkTableClassification(schema *ir.Schema, td *ir.TypeDef, bases map[string]bool, r *Result) {
	fail := func(format string, args ...any) {
		r.errorf(td.Owner, "@classification on %s: %s", td.Name, fmt.Sprintf(format, args...))
	}
	switch {
	case schema.Kind != ir.SchemaKindDB:
		fail("classification belongs on a DB table, and %s is a %s service", schema.Name, schema.Kind)
		return
	case td.Role != ir.RoleDBTable || td.Projection != nil:
		fail("%s is not a database table", td.Name)
		return
	case bases[td.Name]:
		fail("%s is a base class with no table of its own; declare @classification on each table", td.Name)
		return
	case td.Queue != nil || td.JsonField || td.GraphMember != nil:
		fail("%s is not a plain table", td.Name)
		return
	}

	c := td.Classification
	policy := schema.ClassificationPolicy(c.Policy)
	if policy == nil {
		fail("policy %q names no @classificationPolicy in %s", c.Policy, schema.Name)
		return
	}
	hasField := strings.TrimSpace(c.Field) != ""
	hasLevel := strings.TrimSpace(c.Level) != ""
	if hasField == hasLevel {
		fail("requires exactly one of field or level")
		return
	}
	if c.Monotonic && !hasField {
		fail("monotonic requires field (a static level cannot change at runtime)")
	}
	if strings.TrimSpace(c.OverridePermission) != "" && !c.Monotonic {
		fail("overridePermission requires monotonic: true")
	}
	if hasLevel {
		if policy.LevelIndex(c.Level) < 0 {
			fail("level %q is not declared in @classificationPolicy %q (levels: %s)", c.Level, policy.Name, strings.Join(policy.Levels, ", "))
		}
		return
	}
	field := fieldNamed(td, c.Field)
	if field == nil {
		fail("field %q is not a field of %s", c.Field, td.Name)
		return
	}
	if field.TypeRef.IsArray || field.TypeRef.IsMap {
		fail("field %q must be a single string or enum field, not a list or map", c.Field)
		return
	}
	if field.TypeRef.Name == "string" {
		return
	}
	if enumDef := schema.Enums[field.TypeRef.Name]; enumDef != nil {
		for _, val := range enumDef.Values {
			serialized := val.Name
			if val.SerializedAs != "" {
				serialized = val.SerializedAs
			}
			if policy.LevelIndex(serialized) < 0 {
				fail("enum %s value %q on field %q is not a level of @classificationPolicy %q (levels: %s)", enumDef.Name, serialized, c.Field, policy.Name, strings.Join(policy.Levels, ", "))
			}
		}
		return
	}
	fail("field %q has type %s; @classification field must be string or an enum whose values belong to @classificationPolicy %q", c.Field, typeName(field.TypeRef), policy.Name)
}
