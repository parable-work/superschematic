package verify

import (
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/loader/erasure"
	ir "github.com/parable-work/superschematic/ir"
)

// checkErasure verifies @erasureRoot and @erasure("<part>") declarations (#926)
// across DB and non-DB schemas after erasure.Expand has run.
func checkErasure(schema *ir.Schema, _ Input, r *Result) {
	if schema == nil {
		return
	}
	var roots []*ir.TypeDef
	parts := map[string]*ir.TypeDef{}
	var erasureClasses []*ir.TypeDef
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td == nil {
			continue
		}
		if td.ErasureRoot != nil {
			roots = append(roots, td)
		}
		if td.Erasure != nil {
			erasureClasses = append(erasureClasses, td)
		}
	}
	if len(roots) == 0 && len(erasureClasses) == 0 {
		return
	}
	if schema.Kind != ir.SchemaKindDB {
		owner := ""
		name := ""
		if len(roots) > 0 {
			owner, name = roots[0].Owner, roots[0].Name
		} else {
			owner, name = erasureClasses[0].Owner, erasureClasses[0].Name
		}
		r.errorf(owner, "%s: @erasureRoot and @erasure are only allowed in DB schemas (this schema has kind %s)", name, schema.Kind)
		return
	}

	bases := codegen.BaseTypeNames(schema)
	for _, td := range erasureClasses {
		part := td.Erasure.Part
		decorator := `@erasure("` + part + `")`
		if other := parts[part]; other != nil {
			r.typeError(td, "%s marks %s and %s; a schema has one", decorator, other.Name, td.Name)
			continue
		}
		parts[part] = td
		isWork := part == ir.ErasurePartWork
		switch {
		case isWork && td.Queue == nil:
			r.typeError(td, "%s on %s: the work part is the erasure executor's queue; mark the class @queue() too", decorator, td.Name)
		case !isWork && (td.Role != ir.RoleDBTable || td.Queue != nil):
			r.typeError(td, "%s on %s: the class is a table of the database, and no queue", decorator, td.Name)
		case td.ErasureRoot != nil:
			r.typeError(td, "%s on %s: an erasure pipeline table cannot also be an @erasureRoot", decorator, td.Name)
		case td.TenantScoped:
			r.typeError(td, "%s on %s: an erasure pipeline table is global across roots and cannot be @tenantScoped", decorator, td.Name)
		}
		for _, fd := range td.Fields {
			if fd != nil && fd.Origin != ir.OriginErasure {
				r.fieldError(td, fd.Name, "%s on %s: the class declares %s, and the build fills its fields; leave the class empty", decorator, td.Name, fd.Name)
				break
			}
		}
	}

	// Require all four pipeline parts whenever any @erasureRoot or @erasure part is declared.
	var missing []string
	for _, part := range ir.ErasureParts {
		if parts[part] == nil {
			missing = append(missing, `@erasure("`+part+`")`)
		}
	}
	if len(missing) > 0 {
		owner := ""
		if len(roots) > 0 {
			owner = roots[0].Owner
		} else if len(erasureClasses) > 0 {
			owner = erasureClasses[0].Owner
		}
		r.errorf(owner, "%s uses cross-store erasure (#926), and declares no %s: declare an empty class for each", schema.Name, strings.Join(missing, ", "))
	}

	for _, root := range roots {
		checkErasureRoot(schema, root, bases, r)
	}
}

func checkErasureRoot(schema *ir.Schema, root *ir.TypeDef, bases map[string]bool, r *Result) {
	if root.Role != ir.RoleDBTable || root.Queue != nil || root.Projection != nil || root.JsonField || bases[root.Name] {
		r.errorOn(root.Name, root.Owner, "%s: @erasureRoot applies only to a DB table", root.Name)
		return
	}
	// Root must have a single Identity.UUID primary key.
	var keys []*ir.FieldDef
	for _, fd := range root.Fields {
		if fd != nil && fd.Key {
			keys = append(keys, fd)
		}
	}
	if len(keys) != 1 || keys[0].TypeRef.IsArray || keys[0].TypeRef.Name != "Identity.UUID" {
		r.errorOn(root.Name, root.Owner, "%s: @erasureRoot requires a single Identity.UUID @key field", root.Name)
	}

	// Validate retentionExempt entries and anonymize fields.
	for _, ex := range root.ErasureRoot.RetentionExempt {
		target := schema.Types[ex.Table]
		if target == nil || target.Role != ir.RoleDBTable || target.Queue != nil || target.Projection != nil || target.JsonField || bases[target.Name] {
			r.errorOn(root.Name, root.Owner, "%s: @erasureRoot retentionExempt names %s, which is not a DB table of %s", root.Name, ex.Table, schema.Name)
			continue
		}
		if target.Name == root.Name {
			r.errorOn(root.Name, root.Owner, "%s: @erasureRoot retentionExempt cannot list the root table %s itself", root.Name, root.Name)
			continue
		}
		for _, fieldName := range ex.Anonymize {
			var found *ir.FieldDef
			for _, fd := range target.Fields {
				if fd != nil && fd.Name == fieldName {
					found = fd
					break
				}
			}
			if found == nil {
				r.errorOn(root.Name, root.Owner, "%s: @erasureRoot retentionExempt %s anonymize names %q, which is not a field of %s", root.Name, target.Name, fieldName, target.Name)
				continue
			}
			if found.Key {
				r.errorOn(root.Name, root.Owner, "%s: @erasureRoot retentionExempt %s anonymize cannot clear primary key field %q", root.Name, target.Name, fieldName)
				continue
			}
			if found.Required {
				r.errorOn(root.Name, root.Owner, "%s: @erasureRoot retentionExempt %s anonymize field %q must be optional (nullable)", root.Name, target.Name, fieldName)
			}
		}
	}

	// Verify graph derivation and retention-bound table refusal.
	if _, err := erasure.BuildGraph(schema, root); err != nil {
		r.errorOn(root.Name, root.Owner, "%s", err.Error())
	}
	_ = slices.Contains(ir.ErasureApprovals, root.ErasureRoot.ApprovalMode())
}
