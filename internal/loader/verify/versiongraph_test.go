package verify

import (
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// recipeGraph returns a DB schema with a valid version graph: the Recipe
// root, a Step member ordered by position and an Ingredient member whose
// parent is a Step. The scalars carry the SQL mappings hydration gives them.
func recipeGraph() *ir.Schema {
	schema := ir.NewSchema("recipes", ir.SchemaKindDB)
	for name, sql := range map[string]string{"Identity.UUID": "UUID", "Generic.Int64": "BIGINT", "Generic.JSON": "JSONB"} {
		schema.Scalars[name] = &ir.ScalarDef{Name: name, TypeMappings: map[string]string{"sql": sql}}
	}
	key := func() *ir.FieldDef {
		return &ir.FieldDef{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true}
	}
	toRecipe := func() *ir.FieldDef {
		return &ir.FieldDef{Name: "recipe", TypeRef: ir.TypeRef{Name: "Recipe"}, Required: true, Relation: &ir.RelationDef{Type: "Recipe"}}
	}
	schema.Types["Recipe"] = &ir.TypeDef{
		Name: "Recipe", Role: ir.RoleDBTable, Owner: "src/recipe.schema.ts",
		VersionGraph: &ir.VersionGraphConfig{},
		Fields:       []*ir.FieldDef{key(), {Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true}},
	}
	schema.Types["Step"] = &ir.TypeDef{
		Name: "Step", Role: ir.RoleDBTable, Owner: "src/recipe.schema.ts", Versioned: true,
		GraphMember: &ir.GraphMemberConfig{Graph: "Recipe", Order: "position"},
		Fields: []*ir.FieldDef{
			key(), toRecipe(),
			{Name: "position", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true},
			{Name: "timings", TypeRef: ir.TypeRef{Name: "Generic.JSON"}, Required: true, ConflictUnit: ir.ConflictUnitKeyed},
		},
	}
	schema.Types["Ingredient"] = &ir.TypeDef{
		Name: "Ingredient", Role: ir.RoleDBTable, Owner: "src/recipe.schema.ts", Versioned: true,
		GraphMember: &ir.GraphMemberConfig{Graph: "Recipe", Parent: &ir.GraphParent{Key: "stepKey", Of: "Step"}},
		Fields: []*ir.FieldDef{
			key(), toRecipe(),
			{Name: "stepKey", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
			{Name: "quantity", TypeRef: ir.TypeRef{Name: "string"}, Required: true, ConflictUnit: ir.ConflictUnitExcluded},
		},
	}
	return schema
}

// graphQueue is a queue a graph may enqueue on: root, commit, and a
// nullable ref and sequence.
func graphQueue() *ir.TypeDef {
	return &ir.TypeDef{
		Name: "RecipeChanged", Role: ir.RoleEmbeddedStruct, Owner: "src/recipe.schema.ts", Queue: &ir.QueueDef{},
		Fields: []*ir.FieldDef{
			{Name: "root", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
			{Name: "commit", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
			{Name: "ref", TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
			{Name: "sequence", TypeRef: ir.TypeRef{Name: "Generic.Int64"}},
		},
	}
}

// TestVersionGraphDeclarations runs every version graph rule once where it
// holds and once where it breaks. A case with no want must verify clean.
func TestVersionGraphDeclarations(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(s *ir.Schema)
		want   string
	}{
		{name: "the valid graph", mutate: func(*ir.Schema) {}},

		// The root.
		{
			name:   "root on an embedded struct",
			mutate: func(s *ir.Schema) { s.Types["Recipe"].Role = ir.RoleEmbeddedStruct },
			want:   "Recipe: @versionGraph is only allowed on DB table types",
		},
		{
			name: "root with two keys",
			mutate: func(s *ir.Schema) {
				s.Types["Recipe"].Fields = append(s.Types["Recipe"].Fields, &ir.FieldDef{Name: "code", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true})
			},
			want: "Recipe: @versionGraph requires exactly one @key field, found 2",
		},
		{
			name:   "root with a string key",
			mutate: func(s *ir.Schema) { s.Types["Recipe"].Fields[0].TypeRef.Name = "string" },
			want:   "Recipe: @versionGraph requires a UUID @key, and id is string",
		},
		{
			name:   "a PascalCase graph name",
			mutate: func(s *ir.Schema) { s.Types["Recipe"].VersionGraph.Name = "Cookbook" },
		},
		{
			name:   "a graph name that is not PascalCase",
			mutate: func(s *ir.Schema) { s.Types["Recipe"].VersionGraph.Name = "cook_book" },
			want:   `Recipe: @versionGraph name "cook_book" must be a PascalCase identifier`,
		},
		{
			name:   "a positive schema epoch",
			mutate: func(s *ir.Schema) { s.Types["Recipe"].VersionGraph.SchemaEpoch = 3 },
		},
		{
			name:   "a negative schema epoch",
			mutate: func(s *ir.Schema) { s.Types["Recipe"].VersionGraph.SchemaEpoch = -1 },
			want:   "Recipe: @versionGraph schemaEpoch must not be negative",
		},
		{
			name:   "a positive snapshot interval",
			mutate: func(s *ir.Schema) { s.Types["Recipe"].VersionGraph.SnapshotEvery = int64Ptr(1) },
		},
		{
			name:   "a zero snapshot interval",
			mutate: func(s *ir.Schema) { s.Types["Recipe"].VersionGraph.SnapshotEvery = int64Ptr(0) },
			want:   "Recipe: @versionGraph snapshotEvery must be positive",
		},
		{
			name:   "a negative snapshot interval",
			mutate: func(s *ir.Schema) { s.Types["Recipe"].VersionGraph.SnapshotEvery = int64Ptr(-4) },
			want:   "Recipe: @versionGraph snapshotEvery must be positive",
		},
		{
			name: "a generated release type the schema already defines",
			mutate: func(s *ir.Schema) {
				s.Types["RecipeRelease"] = &ir.TypeDef{Name: "RecipeRelease", Role: ir.RoleEmbeddedStruct}
			},
			want: `Recipe: version graph "Recipe" generates RecipeRelease, which the schema already defines`,
		},
		{
			name: "a generated snapshot entry type the schema already defines",
			mutate: func(s *ir.Schema) {
				s.Types["RecipeSnapshotEntry"] = &ir.TypeDef{Name: "RecipeSnapshotEntry", Role: ir.RoleEmbeddedStruct}
			},
			want: `Recipe: version graph "Recipe" generates RecipeSnapshotEntry, which the schema already defines`,
		},
		{
			name:   "a root that is also a member",
			mutate: func(s *ir.Schema) { s.Types["Recipe"].GraphMember = &ir.GraphMemberConfig{Graph: "Recipe"} },
			want:   "Recipe: a type belongs to at most one version graph",
		},
		{
			name: "a graph with no member",
			mutate: func(s *ir.Schema) {
				delete(s.Types, "Step")
				delete(s.Types, "Ingredient")
			},
			want: "Recipe: @versionGraph needs at least one @graphMember type",
		},
		{
			name: "a generated type the schema already defines",
			mutate: func(s *ir.Schema) {
				s.Types["RecipeRef"] = &ir.TypeDef{Name: "RecipeRef", Role: ir.RoleEmbeddedStruct}
			},
			want: `Recipe: version graph "Recipe" generates RecipeRef, which the schema already defines`,
		},
		{
			name:   "a generated enum the schema already defines",
			mutate: func(s *ir.Schema) { s.Enums["RecipeEntityKind"] = &ir.EnumDef{Name: "RecipeEntityKind"} },
			want:   `generates RecipeEntityKind, which the schema already defines`,
		},
		{
			name: "a graph name that steps around a defined type",
			mutate: func(s *ir.Schema) {
				s.Types["RecipeRef"] = &ir.TypeDef{Name: "RecipeRef", Role: ir.RoleEmbeddedStruct}
				s.Types["Recipe"].VersionGraph.Name = "Cookbook"
			},
		},
		{
			name: "two graphs of one name",
			mutate: func(s *ir.Schema) {
				s.Types["Recipe"].VersionGraph.Name = "Book"
				s.Types["Menu"] = &ir.TypeDef{
					Name: "Menu", Role: ir.RoleDBTable, VersionGraph: &ir.VersionGraphConfig{Name: "Book"},
					Fields: []*ir.FieldDef{{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true}},
				}
				s.Types["Course"] = &ir.TypeDef{
					Name: "Course", Role: ir.RoleDBTable, Versioned: true, GraphMember: &ir.GraphMemberConfig{Graph: "Menu"},
					Fields: []*ir.FieldDef{
						{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true},
						{Name: "menu", TypeRef: ir.TypeRef{Name: "Menu"}, Relation: &ir.RelationDef{Type: "Menu"}},
					},
				}
			},
			want: `Recipe: version graph "Book" generates BookRef, which version graph "Book" also generates`,
		},

		// A member.
		{
			name:   "member on an embedded struct",
			mutate: func(s *ir.Schema) { s.Types["Step"].Role = ir.RoleEmbeddedStruct },
			want:   "Step: @graphMember is only allowed on DB table types",
		},
		{
			name:   "member without @versioned",
			mutate: func(s *ir.Schema) { s.Types["Step"].Versioned = false },
			want:   "Step: @graphMember requires @versioned",
		},
		{
			name:   "member without a key",
			mutate: func(s *ir.Schema) { s.Types["Step"].Fields[0].Key = false },
			want:   "Step: @graphMember requires exactly one @key field, found 0",
		},
		{
			name:   "member of a type that is not a root",
			mutate: func(s *ir.Schema) { s.Types["Ingredient"].GraphMember.Graph = "Step" },
			want:   `Ingredient: @graphMember graph "Step" is not a @versionGraph type of this schema`,
		},
		{
			name: "member with no relation to the root",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].Fields = append(s.Types["Step"].Fields[:1], s.Types["Step"].Fields[2:]...)
			},
			want: "Step: @graphMember requires exactly one relation to the graph root Recipe, found 0",
		},
		{
			name: "member with two relations to the root",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].Fields = append(s.Types["Step"].Fields, &ir.FieldDef{Name: "source", TypeRef: ir.TypeRef{Name: "Recipe"}})
			},
			want: "Step: @graphMember requires exactly one relation to the graph root Recipe, found 2",
		},
		{
			name: "member with deletedAt",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].Fields = append(s.Types["Step"].Fields, &ir.FieldDef{Name: "deletedAt", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}})
			},
			want: "Step: a @graphMember cannot have deletedAt",
		},
		{
			name: "member with a field the graph adds",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].Fields = append(s.Types["Step"].Fields, &ir.FieldDef{Name: "ref", TypeRef: ir.TypeRef{Name: "string"}})
			},
			want: "Step: field ref collides with the field @graphMember adds",
		},
		{
			name: "member with a column that only resembles one the graph adds",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].Fields = append(s.Types["Step"].Fields, &ir.FieldDef{Name: "refCode", TypeRef: ir.TypeRef{Name: "string"}})
			},
		},
		{
			name: "member with a field whose column is ref_id",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].Fields = append(s.Types["Step"].Fields, &ir.FieldDef{Name: "refId", TypeRef: ir.TypeRef{Name: "string"}})
			},
			want: "Step: column ref_id collides with the column @graphMember adds for ref",
		},
		{
			name: "member with a field whose column is entity_key",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].Fields = append(s.Types["Step"].Fields, &ir.FieldDef{Name: "entity_key", TypeRef: ir.TypeRef{Name: "Identity.UUID"}})
			},
			want: "Step: column entity_key collides with the column @graphMember adds for entityKey",
		},
		{
			name: "member with a field whose column is deleted_on_ref",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].Fields = append(s.Types["Step"].Fields, &ir.FieldDef{Name: "deleted_on_ref", TypeRef: ir.TypeRef{Name: "boolean"}})
			},
			want: "Step: column deleted_on_ref collides with the column @graphMember adds for deletedOnRef",
		},
		{
			name: "member given ref_id by a @hasMany back reference",
			mutate: func(s *ir.Schema) {
				s.Types["Ref"] = &ir.TypeDef{
					Name: "Ref", Role: ir.RoleDBTable,
					Fields: []*ir.FieldDef{
						{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true},
						{Name: "steps", TypeRef: ir.TypeRef{Name: "Step", IsArray: true}, HasMany: true},
					},
				}
			},
			want: "Step: column ref_id collides with the column @graphMember adds for ref",
		},
		{
			name: "member with a unique index named as the graph's",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].Indexes = []ir.IndexDef{{Keys: ir.IndexKeys("position"), Unique: true, Name: "entity_ref"}}
			},
			want: `Step: index uq_step_entity_ref collides with the index version graph "Recipe" adds to Step`,
		},
		{
			name: "member with a plain index of the graph's purpose name",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].Indexes = []ir.IndexDef{{Keys: ir.IndexKeys("position"), Name: "entity_ref"}}
			},
		},
		{
			name: "an index named as the ref table's",
			mutate: func(s *ir.Schema) {
				s.Types["Recipe"].Indexes = []ir.IndexDef{{Keys: ir.IndexKeys("title"), Unique: true, Name: "ref_root_name"}}
			},
			want: `Recipe: index uq_recipe_ref_root_name collides with the index version graph "Recipe" adds to RecipeRef`,
		},
		{
			name: "an index named as another graph's ref table's",
			mutate: func(s *ir.Schema) {
				s.Types["Recipe"].VersionGraph.Name = "Cookbook"
				s.Types["Recipe"].Indexes = []ir.IndexDef{{Keys: ir.IndexKeys("title"), Unique: true, Name: "ref_root_name"}}
			},
		},
		{
			name: "an index named as the commit table's",
			mutate: func(s *ir.Schema) {
				s.Types["Recipe"].Indexes = []ir.IndexDef{{Keys: ir.IndexKeys("title"), Unique: true, Name: "commit_root_sequence"}}
			},
			want: `Recipe: index uq_recipe_commit_root_sequence collides with the index version graph "Recipe" adds to RecipeCommit`,
		},
		{
			name: "an index named as the patch table's entity index",
			mutate: func(s *ir.Schema) {
				s.Types["Recipe"].Indexes = []ir.IndexDef{{Keys: ir.IndexKeys("title"), Unique: true, Name: "patch_entity"}}
			},
			want: `Recipe: index uq_recipe_patch_entity collides with the index version graph "Recipe" adds to RecipePatch`,
		},
		{
			name: "an unnamed index whose generated name is the patch table's version index",
			mutate: func(s *ir.Schema) {
				s.Types["Recipe"].Fields = append(s.Types["Recipe"].Fields, &ir.FieldDef{Name: "patchEntity", TypeRef: ir.TypeRef{Name: "string"}}, &ir.FieldDef{Name: "version", TypeRef: ir.TypeRef{Name: "string"}})
				s.Types["Recipe"].Indexes = []ir.IndexDef{{Keys: ir.IndexKeys("patchEntity", "version")}}
			},
			want: `Recipe: index idx_recipe_patch_entity_version collides with the index version graph "Recipe" adds to RecipePatch`,
		},
		{
			name: "a unique index whose name only shares the patch version index's purpose",
			mutate: func(s *ir.Schema) {
				s.Types["Recipe"].Indexes = []ir.IndexDef{{Keys: ir.IndexKeys("title"), Unique: true, Name: "patch_entity_version"}}
			},
		},
		{
			name: "a parent of the member's own type",
			mutate: func(s *ir.Schema) {
				s.Types["Ingredient"].GraphMember.Parent.Of = "Ingredient"
			},
		},
		{
			name:   "a parent that is not a member of the graph",
			mutate: func(s *ir.Schema) { s.Types["Ingredient"].GraphMember.Parent.Of = "Recipe" },
			want:   `Ingredient: @graphMember parent.of "Recipe" is not a @graphMember type of graph Recipe`,
		},
		{
			name:   "a parent key that is not a field",
			mutate: func(s *ir.Schema) { s.Types["Ingredient"].GraphMember.Parent.Key = "stepId" },
			want:   `Ingredient: @graphMember parent.key "stepId" is not a field of Ingredient`,
		},
		{
			name:   "a parent key that is not a UUID",
			mutate: func(s *ir.Schema) { s.Types["Ingredient"].GraphMember.Parent.Key = "quantity" },
			want:   `Ingredient: @graphMember parent.key "quantity" must be a UUID field`,
		},
		{
			name:   "an order field that is not Int64 or a string",
			mutate: func(s *ir.Schema) { s.Types["Step"].Fields[2].TypeRef.Name = "number" },
			want:   `Step: @graphMember order "position" must name a Generic.Int64 field or a string field`,
		},
		{
			name: "an order field that is a list of strings",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].Fields[2].TypeRef.Name = "string"
				s.Types["Step"].Fields[2].TypeRef.IsArray = true
			},
			want: `Step: @graphMember order "position" must name a Generic.Int64 field or a string field`,
		},
		{
			name: "a graph that enqueues on a commit and on a release",
			mutate: func(s *ir.Schema) {
				s.Types["RecipeChanged"] = graphQueue()
				s.Types["Recipe"].VersionGraph.EnqueueOnCommit = "RecipeChanged"
				s.Types["Recipe"].VersionGraph.EnqueueOnRelease = "RecipeChanged"
			},
		},
		{
			name:   "enqueueOnCommit that names no queue",
			mutate: func(s *ir.Schema) { s.Types["Recipe"].VersionGraph.EnqueueOnCommit = "Step" },
			want:   `Recipe: @versionGraph enqueueOnCommit names Step, which is not a @queue class of this schema`,
		},
		{
			name: "a queue whose message has no commit",
			mutate: func(s *ir.Schema) {
				q := graphQueue()
				q.Fields = q.Fields[:1]
				s.Types["RecipeChanged"] = q
				s.Types["Recipe"].VersionGraph.EnqueueOnCommit = "RecipeChanged"
			},
			want: `Recipe: @versionGraph enqueueOnCommit: RecipeChanged has no commit field`,
		},
		{
			name: "a release's queue with a required ref",
			mutate: func(s *ir.Schema) {
				q := graphQueue()
				q.Fields[2].Required = true
				s.Types["RecipeChanged"] = q
				s.Types["Recipe"].VersionGraph.EnqueueOnRelease = "RecipeChanged"
			},
			want: `Recipe: @versionGraph enqueueOnRelease: RecipeChanged.ref must be a Identity.UUID, and Nullable for a release`,
		},
		{
			name: "a queue with a required sequence",
			mutate: func(s *ir.Schema) {
				q := graphQueue()
				q.Fields[3].Required = true
				s.Types["RecipeChanged"] = q
				s.Types["Recipe"].VersionGraph.EnqueueOnCommit = "RecipeChanged"
			},
			want: `Recipe: @versionGraph enqueueOnCommit: RecipeChanged.sequence must be a Nullable<Generic.Int64>`,
		},
		{
			name: "a queue with a field the trigger cannot set",
			mutate: func(s *ir.Schema) {
				q := graphQueue()
				q.Fields = append(q.Fields, &ir.FieldDef{Name: "reason", TypeRef: ir.TypeRef{Name: "string"}, Required: true})
				s.Types["RecipeChanged"] = q
				s.Types["Recipe"].VersionGraph.EnqueueOnCommit = "RecipeChanged"
			},
			want: `Recipe: @versionGraph enqueueOnCommit: RecipeChanged.reason is required and has no default`,
		},
		{
			name:   "a member that keeps its released rows",
			mutate: func(s *ir.Schema) { s.Types["Step"].GraphMember.Released = true },
		},
		{
			name: "a released member whose table the schema already defines",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].GraphMember.Released = true
				s.Enums["StepReleased"] = &ir.EnumDef{Name: "StepReleased"}
			},
			want: `Step: @graphMember released adds StepReleased, which the schema already defines`,
		},
		{
			name: "a released member with a content field its table adds",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].GraphMember.Released = true
				s.Types["Step"].Fields = append(s.Types["Step"].Fields, &ir.FieldDef{Name: "sequence", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true})
			},
			want: `Step: field sequence collides with the field @graphMember released adds to StepReleased`,
		},
		{
			name: "a released member whose columns @column names",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].GraphMember.Released = true
				s.Types["Step"].Fields[1].SQLName = "owning_recipe"
				s.Types["Step"].Fields[2].SQLName = "step_position"
			},
		},
		{
			name: "a member field whose @column is a column the graph adds",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].Fields[3].SQLName = "entity_key"
			},
			want: "Step: column entity_key collides with the column @graphMember adds for entityKey",
		},
		{
			name: "a released member with a content column its table adds",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].GraphMember.Released = true
				s.Types["Step"].Fields[2].SQLName = "commit_id"
			},
			want: "Step.position: its column is commit_id, a column @graphMember released adds to StepReleased; give it another name with @column",
		},
		{
			name: "a released member with a content column its root column takes",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].GraphMember.Released = true
				s.Types["Step"].Fields[1].SQLName = "owner"
				s.Types["Step"].Fields[3].SQLName = "owner"
			},
			want: "Step.timings: its column is owner, a column @graphMember released adds to StepReleased",
		},
		{
			name: "a released member with an encrypted content field",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].GraphMember.Released = true
				s.Types["Step"].Fields = append(s.Types["Step"].Fields, &ir.FieldDef{Name: "secret", TypeRef: ir.TypeRef{Name: "string"}, Required: true, EncryptedAtRest: true})
			},
			want: `Step: field secret is Encrypted<T>, whose envelope is bound to its row, and @graphMember released would copy it to StepReleased`,
		},
		{
			name:   "an order that names no field",
			mutate: func(s *ir.Schema) { s.Types["Step"].GraphMember.Order = "rank" },
			want:   `Step: @graphMember order "rank" must name a Generic.Int64 field or a string field`,
		},

		// Conflict units.
		{
			name: "jsonSchema on a @jsonField payload",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].Fields[3].TypeRef.Name = "Schedule"
				s.Types["Step"].Fields[3].JsonField = true
				s.Types["Step"].Fields[3].ConflictUnit = ir.ConflictUnitJSONSchema
			},
		},
		{
			name:   "keyed on a field that is not JSON",
			mutate: func(s *ir.Schema) { s.Types["Ingredient"].Fields[3].ConflictUnit = ir.ConflictUnitKeyed },
			want:   `Ingredient.quantity: @conflictUnit("keyed") needs a JSON object field`,
		},
		{
			name:   "keyed on a list of JSON values",
			mutate: func(s *ir.Schema) { s.Types["Step"].Fields[3].TypeRef.IsArray = true },
			want:   `Step.timings: @conflictUnit("keyed") needs a JSON object field`,
		},
		{
			name:   "a strategy that does not exist",
			mutate: func(s *ir.Schema) { s.Types["Ingredient"].Fields[3].ConflictUnit = "rows" },
			want:   `Ingredient.quantity: @conflictUnit "rows" is not a strategy`,
		},
		// @halfvec (#662): a rounded vector is no content a graph hashes as
		// written, unless the field is excluded from it.
		{
			name: "a halfvec content field",
			mutate: func(s *ir.Schema) {
				addHalfvec(s, "Step", "")
			},
			want: `Step.embedding is @halfvec, which rounds each number it stores, and Step is in a version graph`,
		},
		{
			name: "a halfvec field excluded from the content",
			mutate: func(s *ir.Schema) {
				addHalfvec(s, "Step", ir.ConflictUnitExcluded)
			},
		},
		// Grouped conflict units (#1041): a member that is one unit, and a
		// member's groups of fields.
		{
			name:   "a member that is one unit",
			mutate: func(s *ir.Schema) { s.Types["Ingredient"].GraphMember.ConflictUnit = ir.ConflictUnitMember },
		},
		{
			name:   "a member unit that is not one",
			mutate: func(s *ir.Schema) { s.Types["Ingredient"].GraphMember.ConflictUnit = "row" },
			want:   `Ingredient: @graphMember conflictUnit "row" is not a unit (member)`,
		},
		{
			name:   "a member that is one unit with a field merged by its keys",
			mutate: func(s *ir.Schema) { s.Types["Step"].GraphMember.ConflictUnit = ir.ConflictUnitMember },
			want:   `Step.timings: @conflictUnit("keyed") merges the field by its entries, and @graphMember conflictUnit "member" makes the whole member one unit`,
		},
		{
			name: "a member that is one unit with groups",
			mutate: func(s *ir.Schema) {
				s.Types["Ingredient"].GraphMember.ConflictUnit = ir.ConflictUnitMember
				s.Types["Ingredient"].GraphMember.ConflictGroups = map[string][]string{"place": {"stepKey"}}
			},
			want: `Ingredient: @graphMember conflictUnit "member" makes the whole member one unit, which has no conflictGroups`,
		},
		{
			name: "a group of content fields",
			mutate: func(s *ir.Schema) {
				addField(s, "Step", "title")
				s.Types["Step"].GraphMember.ConflictGroups = map[string][]string{"card": {"position", "title"}}
			},
		},
		{
			name: "a group named as a field",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].GraphMember.ConflictGroups = map[string][]string{"timings": {"position"}}
			},
			want: "Step: @graphMember conflictGroups names a group timings, which is a field or a column of Step",
		},
		{
			name: "a group named as a column",
			mutate: func(s *ir.Schema) {
				s.Types["Ingredient"].GraphMember.ConflictGroups = map[string][]string{"step_key": {"stepKey"}}
			},
			want: `Ingredient: @graphMember conflictGroups name "step_key" must be an identifier`,
		},
		{
			name: "a group named as a field the graph adds",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].GraphMember.ConflictGroups = map[string][]string{"entityKey": {"position"}}
			},
			want: "Step: @graphMember conflictGroups names a group entityKey, which is a field or a column of Step",
		},
		{
			name: "a group with no fields",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].GraphMember.ConflictGroups = map[string][]string{"card": {}}
			},
			want: "Step: @graphMember conflictGroups card lists no fields",
		},
		{
			name: "a group of a field the member lacks",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].GraphMember.ConflictGroups = map[string][]string{"card": {"position", "title"}}
			},
			want: `Step: @graphMember conflictGroups card names "title", which is not a field of Step`,
		},
		{
			name: "a group of a field that is not content",
			mutate: func(s *ir.Schema) {
				s.Types["Ingredient"].GraphMember.ConflictGroups = map[string][]string{"amount": {"stepKey", "quantity"}}
			},
			want: "Ingredient: @graphMember conflictGroups amount names quantity, which is not content",
		},
		{
			name: "a group of the relation to the root",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].GraphMember.ConflictGroups = map[string][]string{"card": {"position", "recipe"}}
			},
			want: "Step: @graphMember conflictGroups card names recipe, which is not content",
		},
		{
			name: "a group of a field merged by its keys",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].GraphMember.ConflictGroups = map[string][]string{"card": {"position", "timings"}}
			},
			want: `Step: @graphMember conflictGroups card names timings, which @conflictUnit("keyed") merges by its entries`,
		},
		{
			name: "a field in two groups",
			mutate: func(s *ir.Schema) {
				addField(s, "Step", "title")
				s.Types["Step"].GraphMember.ConflictGroups = map[string][]string{"card": {"position", "title"}, "place": {"position"}}
			},
			want: "Step: @graphMember conflictGroups names position in both card and place",
		},
		{
			name: "a field twice in a group",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].GraphMember.ConflictGroups = map[string][]string{"card": {"position", "position"}}
			},
			want: "Step: @graphMember conflictGroups card names position more than once",
		},
		// A column the sql generator adds to a member's table that is no
		// field of the member (#1030): the descriptor does not declare
		// it, and every save of the member would fail.
		{
			name: "a search field on a member",
			mutate: func(s *ir.Schema) {
				s.Types["Step"].Fields = append(s.Types["Step"].Fields, &ir.FieldDef{Name: "instruction", TypeRef: ir.TypeRef{Name: "string"}, Required: true, SearchField: true})
			},
			want: "Step.instruction: @searchField adds the generated column search_text to Step, and a version graph's descriptor declares no generated column",
		},
		{
			name: "a search field on a table outside the graph",
			mutate: func(s *ir.Schema) {
				s.Types["Recipe"].Fields[1].SearchField = true
			},
		},
		{
			name: "a list of members on a table the member does not relate to",
			mutate: func(s *ir.Schema) {
				s.Types["Shelf"] = &ir.TypeDef{
					Name: "Shelf", Role: ir.RoleDBTable, Owner: "src/shelf.schema.ts",
					Fields: []*ir.FieldDef{
						{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
						{Name: "steps", TypeRef: ir.TypeRef{Name: "Step", IsArray: true}, HasMany: true},
					},
				}
			},
			want: "Shelf.steps: HasMany<Step> adds the column shelf_id to Step, a @graphMember",
		},
		{
			name: "a list of members on a table the member relates to",
			mutate: func(s *ir.Schema) {
				s.Types["Recipe"].Fields = append(s.Types["Recipe"].Fields, &ir.FieldDef{Name: "steps", TypeRef: ir.TypeRef{Name: "Step", IsArray: true}, HasMany: true})
			},
		},
		{
			name:   "a conflict unit off a member",
			mutate: func(s *ir.Schema) { s.Types["Recipe"].Fields[1].ConflictUnit = ir.ConflictUnitAtomic },
			want:   "Recipe.title: @conflictUnit is only allowed on the fields of a @graphMember type",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			schema := recipeGraph()
			tc.mutate(schema)
			r := Run(schema, Input{})
			if tc.want == "" {
				if len(r.Errors) > 0 {
					t.Fatalf("want a clean verification, got %v", errorStrings(r))
				}
				return
			}
			if !hasError(r, tc.want) {
				t.Fatalf("want an error containing %q, got %v", tc.want, errorStrings(r))
			}
		})
	}
}

func int64Ptr(n int64) *int64 { return &n }

// addField gives a type a required string field.
func addField(s *ir.Schema, typeName, name string) {
	td := s.Types[typeName]
	td.Fields = append(td.Fields, &ir.FieldDef{Name: name, TypeRef: ir.TypeRef{Name: "string"}, Required: true})
}

// addHalfvec gives a type of the graph a @halfvec embedding of 3
// dimensions, with the conflict unit given.
func addHalfvec(s *ir.Schema, typeName, unit string) {
	s.Scalars[ir.VectorScalarName] = &ir.ScalarDef{Name: ir.VectorScalarName}
	dims := 3
	s.Types[typeName].Fields = append(s.Types[typeName].Fields, &ir.FieldDef{
		Name: "embedding", TypeRef: ir.TypeRef{Name: ir.VectorScalarName}, Required: true,
		ValueRules: ir.ValueRules{ValidateDimensions: &dims}, Halfvec: true, ConflictUnit: unit,
	})
}
