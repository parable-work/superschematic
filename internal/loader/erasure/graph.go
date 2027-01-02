package erasure

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// BuildGraphs derives and attaches the deterministic leaf-to-root ErasureGraph
// for every @erasureRoot table in schema. It returns an error if any reachable
// table requiring retention (TypeDef.RequiresRetention) is not listed in the
// root's retentionExempt.
func BuildGraphs(schema *ir.Schema) error {
	if schema == nil || schema.Kind != ir.SchemaKindDB {
		return nil
	}
	for _, root := range schema.ErasureRoots() {
		graph, err := BuildGraph(schema, root)
		if err != nil {
			return err
		}
		root.ErasureRoot.Graph = graph
	}
	return nil
}

// BuildGraph computes the deterministic leaf-to-root ErasureGraph for root in
// schema without mutating root.
func BuildGraph(schema *ir.Schema, root *ir.TypeDef) (*ir.ErasureGraph, error) {
	if schema == nil || root == nil || root.ErasureRoot == nil {
		return nil, nil
	}
	bases := codegen.BaseTypeNames(schema)
	names := slices.Sorted(maps.Keys(schema.Types))

	// Collect all DB tables eligible to participate in an erasure graph.
	tables := make(map[string]*ir.TypeDef, len(names))
	var references []string
	for _, name := range names {
		td := schema.Types[name]
		if !isErasableTable(td, bases) {
			continue
		}
		if td.RowTable != nil && td.RowTable.Feature == ir.OriginReferences {
			references = append(references, td.Name)
		}
		if td.SearchIndex {
			// SearchIndex is cleared via Searchable nodes (store kind "search"),
			// not as an ordinary table row-path node.
			continue
		}
		tables[td.Name] = td
	}
	sort.Strings(references)

	type reachedInfo struct {
		node *ir.ErasureNode
		td   *ir.TypeDef
	}
	reached := map[string]*reachedInfo{
		root.Name: {
			td: root,
			node: &ir.ErasureNode{
				Table:      root.Name,
				Reason:     ir.ErasureViaRoot,
				Versioned:  root.Versioned,
				Searchable: root.Searchable != nil,
			},
		},
	}

	isTenantRoot := root.Tenant != nil
	queue := []string{root.Name}

	for len(queue) > 0 {
		parentName := queue[0]
		queue = queue[1:]
		parent := reached[parentName]
		if parent.node.Retain {
			// The graph never reaches further tables through a retained table.
			continue
		}

		for _, name := range names {
			td := tables[name]
			if td == nil || reached[name] != nil {
				continue
			}
			ex, exempt := root.ErasureRoot.Exemption(td.Name)
			reason, path, ok := reachFromParent(td, parentName, parent.node.Path, root.Name, isTenantRoot, exempt, schema)
			if !ok {
				continue
			}
			node := &ir.ErasureNode{
				Table:      td.Name,
				Reason:     reason,
				Path:       path,
				Versioned:  td.Versioned,
				Searchable: td.Searchable != nil,
				Objects:    td.RowTable != nil && td.RowTable.Feature == ir.OriginAttachments,
			}
			if exempt {
				node.Retain = true
				node.Anonymize = slices.Clone(ex.Anonymize)
			} else if td.RequiresRetention() {
				return nil, fmt.Errorf("%s: @erasureRoot reaches retention-bound table %s; list %s in retentionExempt (with optional anonymize fields) so erasure retains instead of purging its rows (#926)", root.Name, td.Name, td.Name)
			}
			reached[td.Name] = &reachedInfo{td: td, node: node}
			queue = append(queue, td.Name)
		}
	}

	erased := func(table string) bool {
		target := reached[table]
		return target != nil && !target.node.Retain
	}
	for _, name := range names {
		if info := reached[name]; info != nil {
			if err := checkFollowedValue(schema, root, info.td, info.node); err != nil {
				return nil, err
			}
		}
		if info := reached[name]; info != nil && info.node.Retain {
			if err := checkRetainedLinks(root, info.td, info.node, erased); err != nil {
				return nil, err
			}
			continue
		}
		if td := tables[name]; td != nil {
			if err := checkRefusingLinks(root, td, erased, func(table string) bool {
				// Every row of the tenant goes, and a link stays in its tenant.
				return isTenantRoot && td.TenantScoped && tables[table].TenantScoped
			}); err != nil {
				return nil, err
			}
		}
	}

	// Build leaf-to-root dependency graph over all reached tables.
	// Edge child -> parent means child MUST be deleted/anonymized BEFORE parent.
	reachedNames := slices.Sorted(maps.Keys(reached))
	deps := make(map[string]map[string]bool, len(reachedNames)) // parent -> set of children that depend on parent
	rdeps := make(map[string]map[string]bool, len(reachedNames))
	inDegree := make(map[string]int, len(reachedNames))
	for _, name := range reachedNames {
		deps[name] = map[string]bool{}
		rdeps[name] = map[string]bool{}
	}

	addEdge := func(child, parent string) {
		if child == parent || reached[child] == nil || reached[parent] == nil {
			return
		}
		if !rdeps[child][parent] {
			rdeps[child][parent] = true
			deps[parent][child] = true
			inDegree[parent]++
		}
	}

	for _, name := range reachedNames {
		info := reached[name]
		td := info.td
		if name == root.Name {
			continue
		}
		// Direct path parent always comes after child.
		if len(info.node.Path) > 0 {
			addEdge(name, info.node.Path[0].Table)
		}
		// Tenant-scoped tables hold tenant_id REFERENCES tenant(id).
		if isTenantRoot && td.TenantScoped {
			addEdge(name, root.Name)
		}
		// Any to-one FK into another reached table must be deleted before its target.
		for _, fd := range td.Fields {
			if fd == nil || fd.Relation == nil || fd.TypeRef.IsArray || clearedByDatabase(fd) {
				continue
			}
			if target := fd.Relation.Type; target != name && reached[target] != nil {
				addEdge(name, target)
			}
		}
		// VersionGraph members & generated tables must precede the graph root.
		if td.GraphMember != nil && reached[td.GraphMember.Graph] != nil {
			addEdge(name, td.GraphMember.Graph)
		}
	}
	// The database empties some links once the row that they name is gone. A row
	// that is erased as well had better go first all the same: an emptied link may
	// break a @check, and a default may name no row. A reference cycle that needs
	// the other order keeps it.
	waits := func(name, other string) bool {
		seen := map[string]bool{}
		for queue := []string{name}; len(queue) > 0; queue = queue[1:] {
			for _, child := range slices.Sorted(maps.Keys(deps[queue[0]])) {
				if child == other {
					return true
				}
				if !seen[child] {
					seen[child] = true
					queue = append(queue, child)
				}
			}
		}
		return false
	}
	for _, name := range reachedNames {
		if name == root.Name || reached[name].node.Retain {
			continue
		}
		for _, fd := range reached[name].td.Fields {
			if fd != nil && fd.Relation != nil && !fd.TypeRef.IsArray && clearedByDatabase(fd) && !waits(name, fd.Relation.Type) {
				addEdge(name, fd.Relation.Type)
			}
		}
	}

	// Kahn's algorithm with deterministic lexicographical tie-breaking, keeping
	// the root node strictly last.
	emitted := make(map[string]bool, len(reachedNames))
	ordered := make([]*ir.ErasureNode, 0, len(reachedNames))

	pickReady := func() (string, bool) {
		for _, name := range reachedNames {
			if name == root.Name || emitted[name] {
				continue
			}
			if inDegree[name] == 0 {
				return name, true
			}
		}
		return "", false
	}

	nonRootCount := len(reachedNames) - 1
	emit := func(name string) {
		emitted[name] = true
		ordered = append(ordered, reached[name].node)
		if td := reached[name].td; td.Invitations != nil {
			if info := reached[userTableName(schema)]; info != nil {
				if node := invitationsByAddress(schema, td, reached[name].node, info.node); node != nil {
					ordered = append(ordered, node)
					nonRootCount++
				}
			}
		}
		for parent := range rdeps[name] {
			if !emitted[parent] {
				inDegree[parent]--
			}
		}
	}

	for len(ordered) < nonRootCount {
		if next, ok := pickReady(); ok {
			emit(next)
			continue
		}
		// Cycle among remaining non-root tables: pick deterministically,
		// preferring a table with an optional FK into another remaining table
		// so we can detach it before deletion.
		chosen := ""
		for _, name := range reachedNames {
			if name == root.Name || emitted[name] {
				continue
			}
			if hasOptionalRelationToRemaining(reached[name].td, emitted, reachedNames, root.Name) {
				chosen = name
				break
			}
			if chosen == "" {
				chosen = name
			}
		}
		if chosen == "" {
			break
		}
		td := reached[chosen].td
		var detach []string
		for _, fd := range td.Fields {
			if fd == nil || fd.Relation == nil || fd.TypeRef.IsArray || fd.Required || clearedByDatabase(fd) {
				continue
			}
			target := fd.Relation.Type
			if target != chosen && reached[target] != nil && !emitted[target] {
				detach = append(detach, fd.Name)
			}
		}
		sort.Strings(detach)
		reached[chosen].node.Detach = detach
		emit(chosen)
	}
	// Root is always last.
	ordered = append(ordered, reached[root.Name].node)

	return &ir.ErasureGraph{
		Root:       root.Name,
		Tenant:     isTenantRoot,
		Nodes:      ordered,
		References: references,
	}, nil
}

// checkRetainedLinks refuses a retained table with a link to an erased row
// that nothing sets to null: the purge clears node's first hop and its
// anonymize fields, and the database a link that is ON DELETE SET NULL. The
// row another link names could not be deleted, and an erasure that has begun
// to purge cannot be aborted.
func checkRetainedLinks(root, td *ir.TypeDef, node *ir.ErasureNode, erased func(table string) bool) error {
	keeps := fmt.Sprintf("%s: @erasureRoot retentionExempt keeps the rows of %s", root.Name, td.Name)
	if len(node.Path) > 0 && node.Path[0].Tenant {
		return fmt.Errorf("%s, which is @tenantScoped: its %s cannot be null, and the purge deletes the %s it names; mark %s @tenantGlobal() (#926)", keeps, ir.TenantIDColumn, root.Name, td.Name)
	}
	for _, fd := range td.Fields {
		if fd == nil || fd.Relation == nil || fd.TypeRef.IsArray || !erased(fd.Relation.Type) || clearedByDatabase(fd) {
			continue
		}
		target := fd.Relation.Type
		if fd.Required && fd.IsForeignKey() {
			return fmt.Errorf("%s, whose %s is required: the purge sets it to null before it deletes the %s it names; make it Nullable<ForeignKey<%s, %s, { onDelete: %q }>> (#926)", keeps, fd.Name, target, fd.TypeRef.Name, target, fd.Relation.OnDelete)
		}
		if fd.Required {
			return fmt.Errorf("%s, whose %s is required: the purge sets it to null before it deletes the %s it names; make it Nullable<Relation<%s>> (#926)", keeps, fd.Name, target, target)
		}
		first := len(node.Path) > 0 && node.Path[0].Field == fd.Name
		if !first && fd.Relation.OnDelete != "SET NULL" && !slices.Contains(node.Anonymize, fd.Name) {
			return fmt.Errorf("%s, whose %s names a %s the purge deletes: list %s in its anonymize, so the purge sets it to null first (#926)", keeps, fd.Name, target, fd.Name)
		}
	}
	return nil
}

// clearedByDatabase reports whether the delete of the row a plain ID names
// leaves the row that holds it and empties the ID, or gives it its default
// (ForeignKey with onDelete SET NULL or SET DEFAULT): the purge has nothing to
// do for it, in any order.
func clearedByDatabase(fd *ir.FieldDef) bool {
	return fd.IsForeignKey() && (fd.Relation.OnDelete == "SET NULL" || fd.Relation.OnDelete == "SET DEFAULT")
}

// linkReaches reports whether the erasure of the row that a link names reaches
// the row that holds it. A relation's always does, whatever its onDelete. A
// plain ID's (ForeignKey) does what onDelete says: a person's erasure takes a
// row along for having made it only where the schema says CASCADE. In a table
// that retentionExempt keeps, the purge empties the ID.
func linkReaches(fd *ir.FieldDef, exempt bool) bool {
	return !fd.IsForeignKey() || fd.Relation.OnDelete == "CASCADE" || exempt && fd.Relation.OnDelete != "SET DEFAULT"
}

// checkFollowedValue refuses a table that the graph reaches by a link whose
// value alone names several rows, one in each tenant or with each partner
// (within): the purge follows a hop by one column, so it would take along rows
// that name another.
func checkFollowedValue(schema *ir.Schema, root, td *ir.TypeDef, node *ir.ErasureNode) error {
	if len(node.Path) == 0 || node.Path[0].ParentField == "" {
		return nil
	}
	for _, fd := range td.Fields {
		if fd == nil || fd.Name != node.Path[0].Field || !fd.IsForeignKey() {
			continue
		}
		target := schema.Types[fd.Relation.Type]
		if sqlutil.HoldsOnceInAll(target, fd.Relation.Value) {
			continue
		}
		if target.TenantScoped {
			return fmt.Errorf("%s: @erasureRoot reaches the rows of %s by %s, which names a %s by its %s: the tables are @tenantScoped, and each tenant may have a %s of that %s, so the purge would take along the rows of another tenant; have %s hold the key of %s, or give the ForeignKey onDelete SET NULL (#926)",
				root.Name, td.Name, fd.Name, fd.Relation.Type, fd.Relation.Value, fd.Relation.Type, fd.Relation.Value, fd.Name, fd.Relation.Type)
		}
		return fmt.Errorf("%s: @erasureRoot reaches the rows of %s by %s, which names a %s by its %s within %s: the %s alone is several rows', and the purge would take along the rows that name another; have %s hold the key of %s, or give the ForeignKey onDelete SET NULL (#926)",
			root.Name, td.Name, fd.Name, fd.Relation.Type, fd.Relation.Value, strings.Join(fd.Relation.Partners(), " and "), fd.Relation.Value, fd.Name, fd.Relation.Type)
	}
	return nil
}

// keyFieldName includes the generated id when td has no declared key.
func keyFieldName(td *ir.TypeDef) string {
	if key := sqlutil.KeyFieldOf(td); key != nil {
		return key.Name
	}
	return "id"
}

// checkRefusingLinks refuses a plain ID whose onDelete, NO ACTION or RESTRICT,
// would refuse the delete of an erased row: an erasure that has begun to purge
// cannot be aborted. gone says that no row is left by then that holds it.
func checkRefusingLinks(root, td *ir.TypeDef, erased, gone func(table string) bool) error {
	for _, fd := range td.Fields {
		if fd == nil || !fd.IsForeignKey() || fd.TypeRef.IsArray || !erased(fd.Relation.Type) || gone(fd.Relation.Type) {
			continue
		}
		if fd.Relation.OnDelete != "NO ACTION" && fd.Relation.OnDelete != "RESTRICT" {
			continue
		}
		return fmt.Errorf("%s: @erasureRoot erases a %s that %s.%s may name, and its onDelete, %s, refuses the delete: list %s in retentionExempt, so the purge empties %s and keeps the row, or give the ForeignKey onDelete SET NULL or CASCADE (#926)",
			root.Name, fd.Relation.Type, td.Name, fd.Name, fd.Relation.OnDelete, td.Name, fd.Name)
	}
	return nil
}

func isErasableTable(td *ir.TypeDef, bases map[string]bool) bool {
	if td == nil {
		return false
	}
	if td.Role != ir.RoleDBTable && td.Queue == nil {
		return false
	}
	if td.JsonField || td.IsTrait || td.Projection != nil || bases[td.Name] {
		return false
	}
	if td.Erasure != nil {
		return false
	}
	return true
}

func reachFromParent(td *ir.TypeDef, parentName string, parentPath []ir.ErasureHop, rootName string, isTenantRoot, exempt bool, schema *ir.Schema) (string, []ir.ErasureHop, bool) {
	// 1. Direct @tenantScoped table when the root is the @tenant table.
	if isTenantRoot && parentName == rootName && td.TenantScoped {
		return reasonFor(td, ir.ErasureViaTenant), []ir.ErasureHop{{Tenant: true, Table: rootName}}, true
	}

	// 2. Direct to-one FK to parentName.
	for _, fd := range td.Fields {
		if fd == nil || fd.Relation == nil || fd.TypeRef.IsArray || !linkReaches(fd, exempt) {
			continue
		}
		if fd.Relation.Type == parentName {
			path := make([]ir.ErasureHop, 0, len(parentPath)+2)
			path = append(path, ir.ErasureHop{Field: fd.Name, ParentField: fd.Relation.Value, Table: parentName})
			if fd.Relation.Value != "" && len(parentPath) == 0 {
				// The parent is the root, which the last hop names by its key.
				path = append(path, ir.ErasureHop{Field: keyFieldName(schema.Types[parentName]), Table: parentName})
			}
			path = append(path, parentPath...)
			return reasonFor(td, ir.ErasureViaRelation), path, true
		}
	}

	// 3. @attachments / @references sub-tables (fallback if row field is not a relation).
	if td.RowTable != nil && td.RowTable.Row == parentName {
		path := make([]ir.ErasureHop, 0, len(parentPath)+1)
		path = append(path, ir.ErasureHop{Field: td.RowTable.RowField, Table: parentName})
		path = append(path, parentPath...)
		return reasonFor(td, ir.ErasureViaRelation), path, true
	}

	// 4. @graphMember whose graph root is parentName.
	if td.GraphMember != nil && td.GraphMember.Graph == parentName {
		path := make([]ir.ErasureHop, 0, len(parentPath)+1)
		path = append(path, ir.ErasureHop{Field: "root", Table: parentName})
		path = append(path, parentPath...)
		return ir.ErasureViaVersionGraph, path, true
	}

	// 5. Behavior sub-tables and behavior queues owned by parentName.
	if td.BehaviorTable != nil && td.BehaviorTable.Row == parentName {
		path := make([]ir.ErasureHop, 0, len(parentPath)+1)
		path = append(path, ir.ErasureHop{Field: "row", Table: parentName})
		path = append(path, parentPath...)
		return ir.ErasureViaRelation, path, true
	}
	if td.BehaviorQueue != nil && td.BehaviorQueue.Row == parentName {
		path := make([]ir.ErasureHop, 0, len(parentPath)+1)
		path = append(path, ir.ErasureHop{Field: "row", Table: parentName})
		path = append(path, parentPath...)
		return ir.ErasureViaQueue, path, true
	}

	// 6. The rows that name a person by their id and are no relation: whom a
	// table's documents mention (#1348), and who accepted an invitation
	// (#1360).
	person := ""
	switch {
	case td.RowTable != nil && td.RowTable.Feature == ir.OriginMentions:
		if of := schema.Types[td.RowTable.Row]; of != nil && of.Mentions != nil && of.Mentions.People == parentName {
			person = ir.MentionPersonField
		}
	case td.Invitations != nil && parentName == userTableName(schema):
		person = ir.InvitationAcceptedByField
	}
	if person != "" {
		path := make([]ir.ErasureHop, 0, len(parentPath)+1)
		path = append(path, ir.ErasureHop{Field: person, Table: parentName})
		path = append(path, parentPath...)
		return reasonFor(td, ir.ErasureViaRelation), path, true
	}

	// 7. Queue explicitly targeted by @enqueueOnChange on parentName (only if
	// the queue has a relation or is otherwise linked; queues without a linking
	// column are only reached if they carry a tenant column or FK above).
	return "", nil, false
}

// userTableName is the schema's User table's name, or "".
func userTableName(schema *ir.Schema) string {
	if user := schema.UserTable(); user != nil {
		return user.Name
	}
	return ""
}

// invitationsByAddress is the second node of td, the @invitations table that
// node reaches, when user, the User table's node, is erased (#1360): the
// invitations addressed to the address the user signs in with, which nobody
// may have accepted. Nil when the root is the tenant, whose invitations all
// go, and when the root's retentionExempt keeps the table.
func invitationsByAddress(schema *ir.Schema, td *ir.TypeDef, node, user *ir.ErasureNode) *ir.ErasureNode {
	users := schema.UserTable()
	if node.Retain || user.Retain || users.User.Login == "" || len(node.Path) > 0 && node.Path[0].Tenant {
		return nil
	}
	path := []ir.ErasureHop{{Field: ir.InvitationEmailField, ParentField: users.User.Login, Table: users.Name}}
	if len(user.Path) == 0 {
		// The user is the root, which the last hop names by its key.
		for _, fd := range users.Fields {
			if fd != nil && fd.Key {
				path = append(path, ir.ErasureHop{Field: fd.Name, Table: users.Name})
			}
		}
	}
	return &ir.ErasureNode{Table: td.Name, Reason: node.Reason, Path: append(path, user.Path...), Versioned: node.Versioned, Searchable: node.Searchable}
}

func reasonFor(td *ir.TypeDef, fallback string) string {
	switch {
	case td.RowTable != nil && td.RowTable.Feature == ir.OriginAttachments:
		return ir.ErasureViaAttachments
	case td.RowTable != nil && td.RowTable.Feature == ir.OriginReferences:
		return ir.ErasureViaReferences
	case td.RowTable != nil && td.RowTable.Feature == ir.OriginMentions:
		return ir.ErasureViaMentions
	case td.Invitations != nil:
		return ir.ErasureViaInvitations
	case td.Origin == ir.OriginVersionGraph || td.GraphMember != nil:
		return ir.ErasureViaVersionGraph
	case td.Queue != nil:
		return ir.ErasureViaQueue
	default:
		return fallback
	}
}

func hasOptionalRelationToRemaining(td *ir.TypeDef, emitted map[string]bool, reachedNames []string, rootName string) bool {
	if td == nil {
		return false
	}
	inReached := make(map[string]bool, len(reachedNames))
	for _, n := range reachedNames {
		inReached[n] = true
	}
	for _, fd := range td.Fields {
		if fd == nil || fd.Relation == nil || fd.TypeRef.IsArray || fd.Required || clearedByDatabase(fd) {
			continue
		}
		target := fd.Relation.Type
		if target != td.Name && target != rootName && inReached[target] && !emitted[target] {
			return true
		}
	}
	return false
}
