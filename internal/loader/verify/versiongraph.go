package verify

import (
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/graphdesc"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/versiongraph"
	ir "github.com/parable-work/superschematic/ir"
)

// graphNamePattern matches a version graph name: it prefixes generated
// types (PascalCase) and tables (snake_case).
var graphNamePattern = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)

// checkVersionGraphs validates the @versionGraph, @graphMember and
// @conflictUnit declarations before the loader expands them
// (versiongraph.Expand). Everything the expansion and the generated tables
// rely on is checked here, so the expansion itself cannot fail.
func checkVersionGraphs(schema *ir.Schema, r *Result) {
	members := make(map[string][]string)
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td.GraphMember != nil {
			members[td.GraphMember.Graph] = append(members[td.GraphMember.Graph], td.Name)
		}
	}

	generated := make(map[string]string)
	var indexes map[string]string
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td.VersionGraph != nil {
			checkGraphRoot(schema, td, len(members[td.Name]), generated, r)
			if td.Role == ir.RoleDBTable {
				if indexes == nil {
					indexes = authoredIndexNames(schema)
				}
				checkGeneratedIndexes(schema, td, indexes, r)
			}
		}
	}
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td.GraphMember != nil {
			checkGraphMember(schema, td, r)
		}
		checkConflictUnits(td, r)
	}
}

// checkGraphRoot validates one @versionGraph root. generated collects the
// type names every graph so far generates, so two graphs cannot generate
// the same one.
func checkGraphRoot(schema *ir.Schema, td *ir.TypeDef, memberCount int, generated map[string]string, r *Result) {
	if td.Role != ir.RoleDBTable {
		r.errorf(td.Owner, "%s: @versionGraph is only allowed on DB table types (this type has role %s)", td.Name, td.Role)
		return
	}
	if td.GraphMember != nil {
		r.errorf(td.Owner, "%s: a type belongs to at most one version graph; a @versionGraph root cannot also be a @graphMember", td.Name)
	}
	checkGraphKey(schema, td, "@versionGraph", r)
	if name := td.VersionGraph.Name; name != "" && !graphNamePattern.MatchString(name) {
		r.errorf(td.Owner, "%s: @versionGraph name %q must be a PascalCase identifier", td.Name, name)
		return
	}
	if td.VersionGraph.SchemaEpoch < 0 {
		r.errorf(td.Owner, "%s: @versionGraph schemaEpoch must not be negative", td.Name)
	}
	if every := td.VersionGraph.SnapshotEvery; every != nil && *every <= 0 {
		r.errorf(td.Owner, "%s: @versionGraph snapshotEvery must be positive", td.Name)
	}
	if memberCount == 0 {
		r.errorf(td.Owner, "%s: @versionGraph needs at least one @graphMember type", td.Name)
	}
	checkGraphQueue(schema, td, "enqueueOnCommit", td.VersionGraph.EnqueueOnCommit, true, r)
	checkGraphQueue(schema, td, "enqueueOnRelease", td.VersionGraph.EnqueueOnRelease, false, r)
	graphName := td.VersionGraphName()
	for _, suffix := range versiongraph.TypeSuffixes {
		generatedName := graphName + suffix
		if other, ok := generated[generatedName]; ok {
			r.errorf(td.Owner, "%s: version graph %q generates %s, which version graph %q also generates; give one a different @versionGraph name", td.Name, graphName, generatedName, other)
			continue
		}
		generated[generatedName] = graphName
		if definedName(schema, generatedName) {
			r.errorf(td.Owner, "%s: version graph %q generates %s, which the schema already defines; rename it or set @versionGraph({ name })", td.Name, graphName, generatedName)
		}
	}
}

// checkGraphQueue holds the queue a graph enqueues on a commit or on a
// release (D138) to what the trigger can set: a @queue class of the
// schema whose message has a root and a commit, each a required field of
// the root key's scalar; a ref of that scalar and an Int64 sequence when
// it declares them, each nullable where the write may have none (a release
// has no ref, and a commit that is not tagged no sequence; a release's is
// its commit's); and no other
// field the trigger would have to set.
func checkGraphQueue(schema *ir.Schema, td *ir.TypeDef, option, queue string, commit bool, r *Result) {
	if queue == "" {
		return
	}
	message := schema.Types[queue]
	if message == nil || message.Queue == nil {
		r.errorf(td.Owner, "%s: @versionGraph %s names %s, which is not a @queue class of this schema", td.Name, option, queue)
		return
	}
	uuid := ""
	for _, fd := range td.Fields {
		if fd.Key {
			uuid = fd.TypeRef.Name
		}
	}
	single := func(fd *ir.FieldDef, scalar string) bool {
		return fd.TypeRef.Name == scalar && !fd.TypeRef.IsArray && !fd.TypeRef.IsMap && fd.Relation == nil
	}
	seen := map[string]bool{}
	for _, fd := range message.Fields {
		seen[fd.Name] = true
		switch fd.Name {
		case "root", "commit":
			if !fd.Required || !single(fd, uuid) {
				r.errorf(td.Owner, "%s: @versionGraph %s: %s.%s must be a required %s, the %s the trigger sets it from", td.Name, option, queue, fd.Name, uuid, map[bool]string{true: "commit's", false: "release pointer's"}[commit])
			}
		case "ref":
			if !single(fd, uuid) || (!commit && fd.Required) {
				r.errorf(td.Owner, "%s: @versionGraph %s: %s.ref must be a %s, and Nullable for a release, which has no ref", td.Name, option, queue, uuid)
			}
		case "sequence":
			if !single(fd, "Generic.Int64") || fd.Required {
				r.errorf(td.Owner, "%s: @versionGraph %s: %s.sequence must be a Nullable<Generic.Int64>: a commit that is not tagged has none, and a release takes its commit's", td.Name, option, queue)
			}
		default:
			if fd.Required && fd.Default == nil {
				r.errorf(td.Owner, "%s: @versionGraph %s: %s.%s is required and has no default, and the trigger sets root, commit, ref and sequence alone", td.Name, option, queue, fd.Name)
			}
		}
	}
	for _, name := range []string{"root", "commit"} {
		if !seen[name] {
			r.errorf(td.Owner, "%s: @versionGraph %s: %s has no %s field, which says what was written", td.Name, option, queue, name)
		}
	}
}

// definedName reports whether the schema defines a type, enum, union or
// scalar of that name.
func definedName(schema *ir.Schema, name string) bool {
	return schema.Types[name] != nil || schema.Enums[name] != nil ||
		schema.Unions[name] != nil || schema.Scalars[name] != nil
}

// checkGraphMember validates one @graphMember entity kind.
func checkGraphMember(schema *ir.Schema, td *ir.TypeDef, r *Result) {
	cfg := td.GraphMember
	if td.Role != ir.RoleDBTable {
		r.errorf(td.Owner, "%s: @graphMember is only allowed on DB table types (this type has role %s)", td.Name, td.Role)
		return
	}
	if !td.Versioned {
		r.errorf(td.Owner, "%s: @graphMember requires @versioned: a commit's rows live in the member's history", td.Name)
	}
	checkGraphKey(schema, td, "@graphMember", r)

	root := schema.Types[cfg.Graph]
	if root == nil || root.VersionGraph == nil {
		r.errorf(td.Owner, "%s: @graphMember graph %q is not a @versionGraph type of this schema", td.Name, cfg.Graph)
		return
	}

	rootRelations := 0
	for _, fd := range td.Fields {
		if relatesTo(fd, root.Name) {
			rootRelations++
		}
	}
	if rootRelations != 1 {
		r.errorf(td.Owner, "%s: @graphMember requires exactly one relation to the graph root %s, found %d", td.Name, root.Name, rootRelations)
	}
	if fieldNamed(td, "deletedAt") != nil {
		r.errorf(td.Owner, "%s: a @graphMember cannot have deletedAt: a delete on a ref is a row that holds its (entityKey, ref) slot", td.Name)
	}
	for _, name := range versiongraph.MemberFields {
		if fieldNamed(td, name) != nil {
			r.errorf(td.Owner, "%s: field %s collides with the field @graphMember adds", td.Name, name)
		}
	}
	columns := tableColumns(schema, td)
	for i, column := range memberColumns {
		if _, ok := columns[column]; ok && fieldNamed(td, versiongraph.MemberFields[i]) == nil {
			r.errorf(td.Owner, "%s: column %s collides with the column @graphMember adds for %s", td.Name, column, versiongraph.MemberFields[i])
		}
	}

	checkMemberColumns(schema, td, r)

	if parent := cfg.Parent; parent != nil {
		of := schema.Types[parent.Of]
		if of == nil || of.GraphMember == nil || of.GraphMember.Graph != cfg.Graph {
			r.errorf(td.Owner, "%s: @graphMember parent.of %q is not a @graphMember type of graph %s", td.Name, parent.Of, cfg.Graph)
		}
		key := fieldNamed(td, parent.Key)
		switch {
		case key == nil:
			r.errorf(td.Owner, "%s: @graphMember parent.key %q is not a field of %s", td.Name, parent.Key, td.Name)
		case key.Key || !isUUIDField(schema, key):
			r.errorf(td.Owner, "%s: @graphMember parent.key %q must be a UUID field that holds the parent's entityKey", td.Name, parent.Key)
		}
	}
	if cfg.Released {
		// The table of the member's released rows (D139).
		released := td.Name + versiongraph.ReleasedSuffix
		if definedName(schema, released) {
			r.errorf(td.Owner, "%s: @graphMember released adds %s, which the schema already defines; rename it", td.Name, released)
		}
		for _, name := range versiongraph.ReleasedFields {
			if fd := fieldNamed(td, name); fd != nil && versiongraph.ReleasedContent(fd, root.Name) {
				r.errorf(td.Owner, "%s: field %s collides with the field @graphMember released adds to %s", td.Name, name, released)
			}
		}
		checkReleasedColumns(schema, td, root, released, r)
		for _, fd := range td.Fields {
			// An Encrypted<T> column's envelope is bound to its table and
			// its row's key (D85), so the copy a release writes could not
			// be opened where it lands.
			if fd.EncryptedAtRest && versiongraph.ReleasedContent(fd, root.Name) {
				r.errorf(td.Owner, "%s: field %s is Encrypted<T>, whose envelope is bound to its row, and @graphMember released would copy it to %s, where it could not be opened; exclude it with @conflictUnit(\"excluded\") or leave released off", td.Name, fd.Name, released)
			}
		}
	}
	if cfg.Order != "" {
		// An order is an integer, or a string key the core compares by its
		// bytes (D137), which Arrange and OrderKeys make.
		order := fieldNamed(td, cfg.Order)
		if order == nil || (order.TypeRef.Name != "Generic.Int64" && order.TypeRef.Name != "string") || order.TypeRef.IsArray || order.TypeRef.IsMap {
			r.errorf(td.Owner, "%s: @graphMember order %q must name a Generic.Int64 field or a string field", td.Name, cfg.Order)
		}
	}
	checkConflictGrouping(schema, td, root, columns, r)
}

// conflictGroupPattern matches a conflict group's name: an identifier, as
// a field's is, since a conflict names the group where it names a field
// (/<group>).
var conflictGroupPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*$`)

// checkConflictGrouping validates a member's conflictUnit and
// conflictGroups. A member that is one unit has no smaller one: no group,
// and no field merged by its keys. A group is named as no field or column
// of the member, so its path names one unit, and holds content fields
// that each merge whole and are in no other group.
func checkConflictGrouping(schema *ir.Schema, td, root *ir.TypeDef, columns map[string]string, r *Result) {
	cfg := td.GraphMember
	whole := false
	switch cfg.ConflictUnit {
	case "":
	case ir.ConflictUnitMember:
		whole = true
		if len(cfg.ConflictGroups) > 0 {
			r.errorf(td.Owner, "%s: @graphMember conflictUnit %q makes the whole member one unit, which has no conflictGroups", td.Name, cfg.ConflictUnit)
		}
		for _, fd := range td.Fields {
			if fd.ConflictUnit == ir.ConflictUnitKeyed || fd.ConflictUnit == ir.ConflictUnitJSONSchema {
				r.errorf(td.Owner, "%s.%s: @conflictUnit(%q) merges the field by its entries, and @graphMember conflictUnit %q makes the whole member one unit", td.Name, fd.Name, fd.ConflictUnit, cfg.ConflictUnit)
			}
		}
	default:
		r.errorf(td.Owner, "%s: @graphMember conflictUnit %q is not a unit (%s)", td.Name, cfg.ConflictUnit, ir.ConflictUnitMember)
	}
	if whole {
		return
	}
	groups := make([]string, 0, len(cfg.ConflictGroups))
	for name := range cfg.ConflictGroups {
		groups = append(groups, name)
	}
	sort.Strings(groups)
	grouped := map[string]string{}
	for _, group := range groups {
		_, isColumn := columns[group]
		switch {
		case !conflictGroupPattern.MatchString(group):
			r.errorf(td.Owner, "%s: @graphMember conflictGroups name %q must be an identifier", td.Name, group)
		case fieldNamed(td, group) != nil || isColumn || slices.Contains(versiongraph.MemberFields, group) || slices.Contains(memberColumns, group):
			r.errorf(td.Owner, "%s: @graphMember conflictGroups names a group %s, which is a field or a column of %s; a conflict names a group where it names a field", td.Name, group, td.Name)
		}
		fields := cfg.ConflictGroups[group]
		if len(fields) == 0 {
			r.errorf(td.Owner, "%s: @graphMember conflictGroups %s lists no fields", td.Name, group)
		}
		for _, name := range fields {
			fd := fieldNamed(td, name)
			switch {
			case fd == nil:
				r.errorf(td.Owner, "%s: @graphMember conflictGroups %s names %q, which is not a field of %s", td.Name, group, name, td.Name)
				continue
			case !versiongraph.ReleasedContent(fd, root.Name):
				r.errorf(td.Owner, "%s: @graphMember conflictGroups %s names %s, which is not content: a group holds fields a merge compares", td.Name, group, name)
				continue
			case fd.ConflictUnit == ir.ConflictUnitKeyed || fd.ConflictUnit == ir.ConflictUnitJSONSchema:
				r.errorf(td.Owner, "%s: @graphMember conflictGroups %s names %s, which @conflictUnit(%q) merges by its entries; a grouped field merges with its group", td.Name, group, name, fd.ConflictUnit)
			}
			if other, ok := grouped[name]; ok {
				if other == group {
					r.errorf(td.Owner, "%s: @graphMember conflictGroups %s names %s more than once", td.Name, group, name)
				} else {
					r.errorf(td.Owner, "%s: @graphMember conflictGroups names %s in both %s and %s; a field is in at most one group", td.Name, name, other, group)
				}
				continue
			}
			grouped[name] = group
		}
	}
}

// checkMemberColumns refuses a column the sql generator adds to a member's
// table that is no field of the member (#1030). A graph's descriptor
// declares the member's fields' columns and its role columns
// (graphdesc), and a storage adapter refuses a row with any other, so
// every save of the member would fail: the search_text column
// @searchField generates, and the foreign key another table's
// HasMany<Member> adds when the member declares no relation to it.
func checkMemberColumns(schema *ir.Schema, td *ir.TypeDef, r *Result) {
	for _, fd := range td.Fields {
		if fd.SearchField {
			r.errorf(td.Owner, "%s.%s: @searchField adds the generated column %s to %s, and a version graph's descriptor declares no generated column, so no row of the member could be saved; take @searchField off the @graphMember (support follows)", td.Name, fd.Name, searchTextColumn, td.Name)
		}
	}
	columns := map[string]bool{}
	for _, fd := range td.Fields {
		switch {
		case isTableRelation(schema, fd) && (fd.TypeRef.IsArray || fd.TypeRef.IsMap):
		case isTableRelation(schema, fd):
			columns[sqlutil.ForeignKeyColumn(fd)] = true
		default:
			columns[sqlutil.ColumnName(fd)] = true
		}
	}
	for _, name := range sortedTypeNames(schema.Types) {
		parent := schema.Types[name]
		if !isDBTable(parent) {
			continue
		}
		column := sqlutil.TableName(parent) + "_id"
		if columns[column] {
			continue
		}
		for _, fd := range parent.Fields {
			if fd.HasMany && !fd.ManyToMany && fd.TypeRef.IsArray && !fd.JsonField && fd.TypeRef.Name == td.Name {
				r.errorf(parent.Owner, "%s.%s: HasMany<%s> adds the column %s to %s, a @graphMember, and a version graph's descriptor declares a member's own fields alone, so no row of the member could be saved; declare the relation on %s (a Relation<%s> field whose column is %s)", parent.Name, fd.Name, td.Name, column, td.Name, td.Name, parent.Name, column)
				break
			}
		}
	}
}

// checkReleasedColumns holds the columns of member's content fields, which
// its released table copies, to the columns that table adds beside them
// (D139): its own id, the member's root column, and the entity_key,
// commit_id and sequence of versiongraph.ReleasedFields. A field of one of those
// names is refused where checkGraphMember checks the names; a field whose
// column @column names (D85) is held here.
func checkReleasedColumns(schema *ir.Schema, member, root *ir.TypeDef, released string, r *Result) {
	added := map[string]bool{"id": true, graphdesc.EntityKeyColumn: true, "commit_id": true, "sequence": true}
	for _, fd := range member.Fields {
		if relatesTo(fd, root.Name) {
			added[sqlutil.ColumnNameIn(schema, fd)] = true
		}
	}
	for _, fd := range member.Fields {
		if !versiongraph.ReleasedContent(fd, root.Name) || slices.Contains(versiongraph.ReleasedFields, fd.Name) {
			continue
		}
		if column := sqlutil.ColumnNameIn(schema, fd); added[column] {
			r.errorf(member.Owner, "%s.%s: its column is %s, a column @graphMember released adds to %s; give it another name with @column", member.Name, fd.Name, column, released)
		}
	}
}

// memberColumns are the columns of versiongraph.MemberFields, in order.
var memberColumns = []string{graphdesc.EntityKeyColumn, graphdesc.RefColumn, graphdesc.TombstoneColumn}

// authoredIndexNames maps the identifier of every index the schema's DB
// tables declare to the type that declares it. Postgres keeps index names
// in one namespace per schema, so an index on any table can collide with
// one the expansion adds. An index whose name the SQL generator refuses is
// left to it.
func authoredIndexNames(schema *ir.Schema) map[string]string {
	names := map[string]string{}
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if !isDBTable(td) {
			continue
		}
		for _, idx := range td.Indexes {
			if len(idx.Keys) == 0 {
				continue
			}
			if id, err := sqlutil.IndexNameIn(td, idx.Keys, idx.Name, idx.Unique); err == nil {
				names[id] = td.Name
			}
		}
	}
	return names
}

// checkGeneratedIndexes refuses an authored index whose identifier equals
// one the expansion of the graph rooted at root adds.
func checkGeneratedIndexes(schema *ir.Schema, root *ir.TypeDef, authored map[string]string, r *Result) {
	for _, gen := range versiongraph.Indexes(schema, root) {
		id, err := sqlutil.IndexName(codegen.ToSnakeCase(gen.Type), gen.Index.Keys, gen.Index.Name, gen.Index.Unique)
		if err != nil {
			continue
		}
		if owner, ok := authored[id]; ok {
			td := schema.Types[owner]
			r.errorf(td.Owner, "%s: index %s collides with the index version graph %q adds to %s; give it another name", td.Name, id, root.VersionGraphName(), gen.Type)
		}
	}
}

// checkGraphKey checks the one UUID @key a graph root and a graph member
// need: the generated tables reference it and pin its versions.
func checkGraphKey(schema *ir.Schema, td *ir.TypeDef, decorator string, r *Result) {
	var keys []*ir.FieldDef
	for _, fd := range td.Fields {
		if fd.Key {
			keys = append(keys, fd)
		}
	}
	if len(keys) != 1 {
		r.errorf(td.Owner, "%s: %s requires exactly one @key field, found %d", td.Name, decorator, len(keys))
		return
	}
	if !isUUIDField(schema, keys[0]) {
		r.errorf(td.Owner, "%s: %s requires a UUID @key, and %s is %s", td.Name, decorator, keys[0].Name, keys[0].TypeRef.Name)
	}
}

// checkConflictUnits validates each @conflictUnit on a type's fields.
func checkConflictUnits(td *ir.TypeDef, r *Result) {
	for _, fd := range td.Fields {
		if fd.ConflictUnit == "" {
			continue
		}
		switch fd.ConflictUnit {
		case ir.ConflictUnitAtomic, ir.ConflictUnitExcluded:
		case ir.ConflictUnitKeyed, ir.ConflictUnitJSONSchema:
			if !isJSONObjectField(fd) {
				r.errorf(td.Owner, "%s.%s: @conflictUnit(%q) needs a JSON object field (Generic.JSON or @jsonField)", td.Name, fd.Name, fd.ConflictUnit)
			}
		default:
			r.errorf(td.Owner, "%s.%s: @conflictUnit %q is not a strategy (atomic, keyed, jsonSchema, excluded)", td.Name, fd.Name, fd.ConflictUnit)
		}
		if td.GraphMember == nil {
			r.errorf(td.Owner, "%s.%s: @conflictUnit is only allowed on the fields of a @graphMember type", td.Name, fd.Name)
		}
	}
}

// relatesTo reports whether fd is a to-one relation to the named table.
func relatesTo(fd *ir.FieldDef, table string) bool {
	if fd.TypeRef.IsArray || fd.TypeRef.IsMap || fd.JsonField {
		return false
	}
	if fd.Relation != nil && fd.Relation.Type != "" {
		return fd.Relation.Type == table
	}
	return fd.TypeRef.Name == table
}

func fieldNamed(td *ir.TypeDef, name string) *ir.FieldDef {
	for _, fd := range td.Fields {
		if fd.Name == name {
			return fd
		}
	}
	return nil
}

// isUUIDField reports whether fd is a single value of a scalar stored as a
// Postgres UUID.
func isUUIDField(schema *ir.Schema, fd *ir.FieldDef) bool {
	if fd.TypeRef.IsArray || fd.TypeRef.IsMap || fd.JsonField || fd.Relation != nil {
		return false
	}
	scalar := schema.Scalars[fd.TypeRef.Name]
	return scalar != nil && strings.EqualFold(scalar.TypeMappings["sql"], "UUID")
}

// isJSONObjectField reports whether fd holds one JSON object: a
// Generic.JSON value or a @jsonField payload, not a list of them.
func isJSONObjectField(fd *ir.FieldDef) bool {
	if fd.TypeRef.IsArray || fd.TypeRef.IsMap {
		return false
	}
	return fd.JsonField || fd.TypeRef.Name == "Generic.JSON"
}
