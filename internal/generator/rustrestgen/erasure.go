package rustrestgen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
)

// ErasureFile is the generated module file serving @erasureOperations routes (#926).
const ErasureFile = "erasure.rs"

// ErasureInfo describes one @erasureOperations(Root) route served by src/erasure.rs.
type ErasureInfo struct {
	Database string
	Op       string
	Root     string
}

func erasureInfo(endpoint apigen.EndpointInfo, info EndpointInfo) (*ErasureInfo, error) {
	op := endpoint.ErasureOperation()
	if op == nil {
		return nil, nil
	}
	if op.Database == "" || op.Root == "" || op.Op == "" {
		return nil, fmt.Errorf("rustrestgen: %s.%s serves erasure (#926) with incomplete marker", info.Namespace, info.Name)
	}
	return &ErasureInfo{
		Database: op.Database,
		Op:       op.Op,
		Root:     op.Root,
	}, nil
}

// HasErasureOperations reports whether the Rust API serves any @erasureOperations routes.
func (o *APIOutput) HasErasureOperations() bool {
	return len(o.ErasureEndpoints()) > 0
}

// HasErasureService reports whether the crate builds the erasure service its
// routes run through, which Wired::erasure answers: the runtime's executor,
// over the API's database.
func (o *APIOutput) HasErasureService() bool {
	return o.HasErasureOperations() && o.Deps != nil && o.Deps.Erasure != nil && !o.Deps.SQLite
}

// ErasureDatabase is the database the erasure operations run on, or "".
func (o *APIOutput) ErasureDatabase() string {
	for _, ep := range o.ErasureEndpoints() {
		return ep.Erasure.Database
	}
	return ""
}

// ErasureTableLines are the fields of table's TablePlan that are not its
// type's defaults, as rustfmt lays a struct's out.
func ErasureTableLines(table sqlutil.ErasureTable) []string {
	owned := func(s string) string { return rustString(s) + ".to_owned()" }
	list := func(names []string) string {
		quoted := make([]string, len(names))
		for i, name := range names {
			quoted[i] = owned(name)
		}
		return "vec![" + strings.Join(quoted, ", ") + "],"
	}
	lines := []string{
		"type_name: " + owned(table.Type) + ",",
		"table_name: " + owned(table.SQLTable) + ",",
		"pk_column: " + owned(table.KeyColumn) + ",",
	}
	if len(table.Path) > 0 {
		lines = append(lines, "path: vec![")
		for _, hop := range table.Path {
			lines = append(lines,
				"    TableHop {",
				"        column: "+owned(hop.Column)+",",
				"        parent_table: "+owned(hop.ParentTable)+",",
				"        parent_pk_column: "+owned(hop.ParentKeyColumn)+",",
				"    },")
		}
		lines = append(lines, "],")
	}
	if table.Retain {
		lines = append(lines, "retain: true,")
	}
	if len(table.Anonymize) > 0 {
		lines = append(lines, "anonymize_cols: "+list(table.Anonymize))
	}
	if len(table.Detach) > 0 {
		lines = append(lines, "detach_cols: "+list(table.Detach))
	}
	if table.History != "" {
		lines = append(lines, "versioned: true,", "history_table: Some("+owned(table.History)+"),")
	}
	if table.Searchable {
		lines = append(lines, "searchable: true,")
	}
	return append(lines, "..TablePlan::default()")
}

// ErasureHops reports whether a table of the erasure's roots is not the
// root's own, whose plan names a TableHop.
func (o *APIOutput) ErasureHops() bool {
	return slices.ContainsFunc(o.Deps.Erasure.Roots, func(root sqlutil.ErasureRoot) bool {
		return slices.ContainsFunc(root.Tables, func(table sqlutil.ErasureTable) bool { return len(table.Path) > 0 })
	})
}

// ErasureEndpoints returns all erasure endpoints in route order.
func (o *APIOutput) ErasureEndpoints() []EndpointInfo {
	var out []EndpointInfo
	for _, ep := range o.Endpoints {
		if ep.Erasure != nil {
			out = append(out, ep)
		}
	}
	return out
}

// ErasureInterfacesUse renders the `use crate::interfaces::{...};` statement for src/erasure.rs.
func (o *APIOutput) ErasureInterfacesUse() string {
	var names []string
	for _, ep := range o.ErasureEndpoints() {
		names = append(names, ep.ArgsName)
	}
	return "use crate::interfaces::{" + joinNames(names) + "};"
}
