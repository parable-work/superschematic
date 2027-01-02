package tsgen

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/behaviortypes"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// The behaviors of a table that composes them, in orm.ts (D103): a DB type
// that writes `status: Workflow<{ ... }>` or `implements Timers<Ticket, {
// ... }>` stays a table, and the fields the behavior owns are columns of it
// that its row holds and the inputs of its create, update and upsert leave
// out. orm.ts embeds the database's layout document (behaviorlayout.Of),
// which the HTTP runtime's adapter (runtime/http/typescript/src/rules.ts)
// reads to run the behaviors' core inside the ORM's transaction, imports
// the core from the rules package (naming.RulesNpmPackage) and passes it
// to ormOf (withRulesCore), and types each use's operations as members of
// the table's repository under the use's member,
// orm.order.status.transition(key, { to: 'paid' }) and
// orm.ticket.timers.fireTimer(key, { deadline: 'respond' }), and each
// operation of the table as a whole (D104), a declaration's scope schema,
// as one that takes no key, orm.account.pool.pick({ exclude: [...] }),
// which the adapter runs as a command without a row. A table whose
// behaviors arm deadlines has runDeadline, and one whose writes its
// behaviors hear runChange, which a behavior worker's handlers call, one
// whose behaviors emit events runEvent (D104), which hands one of its event
// queue to the project's handler, and one whose behaviors keep sub-tables
// or arm deadlines has no upserts. A
// table one of whose uses takes a precondition (D16, D104) types the
// preconditions a write presents as <Type>Preconditions, each such use's
// entry by its id, which updateOne, deleteOne and each operation take in
// their options. Nothing here names a behavior: the operations, their
// parameters and results, the preconditions and the owned fields' types
// come from each behavior's declaration, narrowed by its config where
// behaviortypes narrows one.

// repositoryMembers are the members of a table's repository in the HTTP
// runtime (runtime/http/typescript/src/orm.ts's TableRepository), which a
// use's id, the member its operations sit under, may not take: its methods
// (Repository, SoftDeleteRepository, EncryptedRepository and
// VectorRepository), then the members it keeps for itself, which the
// runtime refuses to shadow as well (bindUses) and the build refuses
// first. TestRepositoryMembersAreTheRuntimes holds the list to orm.ts.
var repositoryMembers = []string{
	"getOne", "getManyByIds", "findOne", "findMany", "findPage",
	"createOne", "createMany", "updateOne", "updateOneIfVersion", "updateMany", "upsertOne", "upsertOneResult", "upsertMany",
	"deleteOne", "deleteOneIfVersion", "deleteMany", "hardDeleteOne", "restore", "mergeInto", "nearest", "reencrypt", "refresh",
	"getVersion", "getVersions", "listVersions", "getAsOf", "listAsOfBy", "pruneHistory",

	"constructor", "encrypted", "behaviors", "createParams", "peers", "orm", "def", "runner", "acting", "keys", "rules", "behaviorCaller", "user",
	"peer", "selects", "selection", "selectText", "strip", "related", "hydrate", "joinPairs", "clauses", "column",
	"keyColumn", "audit", "decode", "read", "atomically", "cell", "ring", "open", "seal", "sealed",
	"sealedUpdate", "setsEncrypted", "encode", "requireUser", "conditions", "group", "whereOf", "liveWhere",
	"hasVersion", "versionMiss", "updateOneFenced", "deleteOneFenced", "hardDeleteOneFenced",
	"encodedKey", "missingRow", "probeKey", "guardedKeyRows", "assertFences", "updateByKey", "deleteByKey",
	"orderBy", "loaded", "nearestSettings", "stamped", "insertValue", "insertable", "importColumns", "insertOne",
	"insertOrder", "insertTuples", "setClauses", "compareAs", "stamp", "uniqueKey", "expressionKey",
	"keyColumns", "upsertStatement", "upsertDiffers", "upsertRow", "upsertPlan", "upsertBatch",
	"upsertBatchStatement", "upsertKeyTexts", "matchUpserted", "upsertBatches", "heldRow", "rowsOfKeys", "resealed", "rulesHost",
	"caller", "columnNamed", "ownedColumns", "coreOwn", "createColumns", "updateColumns",
	"operationColumns", "nowColumns", "wireKey", "signalKey", "createThroughCore", "updateThroughCore", "deleteThroughCore",
	"restoreThroughCore", "coreWriteError", "deletedCondition", "readWhere", "readOrder",
	"notFound", "keptNotFound", "namesAnother", "operate", "operateTable", "operateView", "operationStamps", "createdColumns", "recordsActor", "bindUses", "refuseOwnedUpdate", "refuseUpsert", "upsertInputs", "actor",
	"clearActor", "runDeadline", "runChange", "runEvent", "refusePreconditions",
	"viewer", "sees", "held", "accessConditions", "filterConditions", "reachFilter", "requireReach", "reachesRow", "requireCreatedReach", "grantCreatedTarget", "refuseHeldUpsert",
	"wakeChangesAndSearch", "wakeSearch",
	// A merge's rows and a table operation's answer under per-record
	// access (D147, D156), and the documents a merge writes (#1348).
	"peerOfType", "keepAnsweredRow", "repointDocuments",
	// The repositories on SQLite and D1 (D182).
	"refuseOnD1", "createRows", "upsertBatchesOnSQLite", "keyRead", "keysStatement",
	// ID-list delta updates (#814).
	"readLiveRow", "splitListOps", "resolveListUpdateMiss", "coreListOps",
	// Row-level multi-tenancy (#923).
	"boundTenant", "tenantColumnRaw", "tenantColumnQuoted", "tenantColumnQualified",
	// Version fences and @versioned history readers (#655, D106).
	"assertExpectedVersion", "throwVersionOrNotFound", "requireHistory", "historyColumns", "decodeHistoryImage", "historyTimestamp", "historyLimitOffset", "parseHistoryRecordedAt",
	"resolveTenantForReadOrModify", "requireTenantForInsert",
	"tenantConditionSql", "tenantAndSql", "tenantQualifiedAndSql", "tenantTail",
	"withTenantTransaction", "keyRowsIncludesTenant",
	// A tenant's row before a write that names it by its key alone (#923).
	"requireTenantReach", "requireWriteReach", "onReachedRow",
	// The levels of an @audience and its parent (#1324).
	"unreached", "requireParents", "requireChange", "requireProposal", "holdsValues", "sharesAny", "shareRule",
	// A link alone, the id that stands for the members, and whom an edit's
	// mentions tell (#1360, #1348).
	"linkAlone", "refuseLink", "refuseMembersId", "tellsMentions", "unheld",
	// Tamper-evident hash-chained audit logs (#925).
	"append", "verifyChain", "exportChain", "readChainEntries", "chainDefinition", "auditPayload",
}

// ORMUse is a use of a behavior on a table as orm.ts writes it: ID, the
// use's id, the anchor field or the behavior's name; Member, the
// repository's member its operations sit under (behaviorlayout.UseMember:
// the anchor field, or timers for implements Timers); Behavior, its
// registered name; its operations on a row, which take the row's key; its
// operations on the table as a whole (D104), which take none; and the
// fields the core's read computes, which its view reads through the core
// as the caller (#713, #812), and ViewType their TypeScript type, as the
// use's config narrows each: { readonly unread?: number }.
type ORMUse struct {
	ID              string
	Member          string
	Behavior        string
	Operations      []ORMOperation
	TableOperations []ORMOperation
	View            []string
	ViewType        string
}

// HasOperations reports whether the use has an operation of either kind.
func (u ORMUse) HasOperations() bool {
	return len(u.Operations) > 0 || len(u.TableOperations) > 0
}

// HasMember reports whether the repository holds a member for the use: it
// has an operation of either kind, or a view (Rollups', which has no
// operation, #812).
func (u ORMUse) HasMember() bool {
	return u.HasOperations() || len(u.View) > 0
}

// ViewFields is the use's view's fields as the type argument of UseView
// writes them: "unread" | "other".
func (u ORMUse) ViewFields() string {
	quoted := make([]string, len(u.View))
	for i, field := range u.View {
		quoted[i] = tsutil.QuoteDouble(field)
	}
	return strings.Join(quoted, " | ")
}

// ORMOperation is a use's operation as orm.ts types it: its name, its
// declaration's description, and the TypeScript types of its parameters
// and result, from its paramsSchema and resultSchema as the use's config
// narrows them, or unknown where a schema has no type orm.ts can write.
type ORMOperation struct {
	Name   string
	Doc    string
	Params string
	Result string
}

// ORMPrecondition is the precondition a use of a table takes (D16, D104),
// as orm.ts types it in <Type>Preconditions: the use's id, the member a
// write's preconditions name it by, its behavior, and the TypeScript type
// of its entry, from the behavior's preconditionSchema.
type ORMPrecondition struct {
	ID       string
	Behavior string
	Type     string
}

// ORMCreateBehavior is the create parameters a use of a table takes
// (#729), as orm.ts types them in <Type>CreateBehaviors: the use's id, the
// member a create's behaviors name it by, its behavior, and the TypeScript
// type of its entry, from the behavior's createParamsSchema.
type ORMCreateBehavior struct {
	ID       string
	Member   string
	Behavior string
	Type     string
}

// ormRules is what orm.ts writes of schema's tables whose fields are
// behaviors: the layout document, each table's uses by its type, the
// TypeScript type of each owned field whose declared type its use's
// config narrows (a state machine's states), by type and field, and the
// preconditions each table's uses take, by type. It is nil for a schema
// with no such table.
type ormRules struct {
	layout        *behaviorlayout.Layout
	uses          map[string][]ORMUse
	types         map[string]map[string]string
	preconditions map[string][]ORMPrecondition
	// createBehaviors are the create parameters each table's uses take,
	// by type (#729).
	createBehaviors map[string][]ORMCreateBehavior
}

// typeScriptRules builds ormRules for schema, whose behaviors reg declares.
func typeScriptRules(schema *ir.Schema, reg *registry.Registry, tables []sqlutil.TableModel) (*ormRules, error) {
	layout, err := behaviorlayout.OfTables(schema, reg, tables)
	if err != nil || layout == nil {
		return nil, err
	}
	out := &ormRules{layout: layout, uses: map[string][]ORMUse{}, types: map[string]map[string]string{}, preconditions: map[string][]ORMPrecondition{}, createBehaviors: map[string][]ORMCreateBehavior{}}
	for _, name := range slices.Sorted(maps.Keys(layout.Types)) {
		table := layout.Types[name]
		td := schema.Types[name]
		out.types[name] = map[string]string{}
		for _, use := range table.Uses {
			member := use.Member
			if member == "" {
				member = use.ID
			}
			// A field use is named by its field, a use the table implements
			// by the behavior.
			where := "field " + use.ID
			if use.Anchor == "" {
				where = "implements " + use.Behavior
			}
			// A use with no operations (Reactions) puts no member on the
			// repository (D103).
			if (len(use.Operations) > 0 || len(use.View) > 0) && slices.Contains(repositoryMembers, member) {
				if use.Anchor == "" {
					return nil, fmt.Errorf("tsgen: table %s: implements %s would put its operations under the repository's member %s, which the repository holds itself", name, use.Behavior, member)
				}
				return nil, fmt.Errorf("tsgen: table %s: the behavior %s on field %s would put its operations under the repository's member %s, which the repository holds itself; rename the field", name, use.Behavior, use.ID, member)
			}
			var ref ir.BehaviorRef
			for _, each := range td.TableBehaviors() {
				if each.UseID() == use.ID {
					ref = each
				}
			}
			declaration, ok := reg.Behavior(use.Behavior)
			if !ok {
				return nil, fmt.Errorf("tsgen: table %s: %s: behavior %s is not registered", name, where, use.Behavior)
			}
			narrowed, err := behaviortypes.NarrowFor(declaration, ref, behaviortypes.Target{
				Schema:     schema.Name,
				Base:       td.Name + codegen.ToPascalCase(member),
				Document:   schema,
				Instance:   td,
				SpecFields: layout.SpecFields,
			})
			if err != nil {
				return nil, fmt.Errorf("tsgen: table %s: %s: behavior %s: %w", name, where, use.Behavior, err)
			}
			aliases := map[string]any{}
			for _, alias := range narrowed.Aliases {
				aliases[alias.Name] = alias.Schema
			}
			for _, field := range use.Fields {
				if !slices.Contains(behaviorFieldBuiltins, field.Type) {
					continue
				}
				if shape, ok := narrowed.Fields[field.Name]; ok {
					if rendered := renderNarrowed(shape.Schema, aliases, schema.Scalars, "  "); rendered != "unknown" {
						out.types[name][field.Field] = rendered
					}
				}
			}
			// A use whose behavior takes a precondition (Lease's fencing
			// token) is a member of the table's <Type>Preconditions, by its
			// id, as the core's command keys it.
			if narrowed.Preconditions != nil {
				out.preconditions[name] = append(out.preconditions[name], ORMPrecondition{ID: use.ID, Behavior: use.Behavior, Type: renderNarrowed(narrowed.Preconditions, aliases, schema.Scalars, "  ")})
			}
			// A use whose behavior takes create parameters (Recurrence's
			// recurrence) is a member of the table's <Type>CreateBehaviors, by its
			// member, which the repository maps to its id (#729).
			if narrowed.CreateParams != nil {
				out.createBehaviors[name] = append(out.createBehaviors[name], ORMCreateBehavior{ID: use.ID, Member: member, Behavior: use.Behavior, Type: renderNarrowed(narrowed.CreateParams, aliases, schema.Scalars, "  ")})
			}
			ormUse := ORMUse{ID: use.ID, Member: member, Behavior: use.Behavior, View: use.View}
			if len(use.View) > 0 {
				// The view's fields as the config narrows them (#812):
				// Rollups' values by each rollup's function.
				members := make([]string, len(use.View))
				for i, field := range use.View {
					rendered := "unknown"
					if shape, ok := narrowed.Fields[field]; ok {
						rendered = renderNarrowed(shape.Schema, aliases, schema.Scalars, "    ")
					}
					members[i] = "    readonly " + field + "?: " + rendered + ";"
				}
				ormUse.ViewType = "{\n" + strings.Join(members, "\n") + "\n  }"
			}
			for _, op := range use.Operations {
				var doc string
				for _, declared := range declaration.Operations {
					if declared.Name == op.Name {
						doc = declared.Description
					}
				}
				operation := ORMOperation{
					Name:   op.Name,
					Doc:    doc,
					Params: renderNarrowed(narrowed.Params[op.Name], aliases, schema.Scalars, "      "),
					Result: renderNarrowed(narrowed.Results[op.Name], aliases, schema.Scalars, "      "),
				}
				// An operation of the table as a whole takes no key (D104).
				if op.Table {
					ormUse.TableOperations = append(ormUse.TableOperations, operation)
					continue
				}
				ormUse.Operations = append(ormUse.Operations, operation)
			}
			if ormUse.HasMember() {
				out.uses[name] = append(out.uses[name], ormUse)
			}
		}
	}
	return out, nil
}

// behaviorFieldBuiltins are the builtin types a declared field may take,
// whose owned field's TypeScript type a narrowing may make precise; a
// scalar's is its scalar's type.
var behaviorFieldBuiltins = []string{"string", "number", "boolean"}

// renderNarrowed writes a narrowed JSON Schema as a TypeScript type at an
// indent, each type the narrowing names written in place and each
// description left out: unknown for a schema orm.ts cannot write without a
// type it does not declare (a JSON object of no named members). Scalars the
// schema declares render as T.<ScalarAlias>.
func renderNarrowed(schema any, aliases map[string]any, scalars map[string]*ir.ScalarDef, indent string) string {
	if schema == nil {
		return "unknown"
	}
	r := behaviortypes.TSRenderer{
		ScalarType: func(canonical string) string {
			if scalars[canonical] == nil {
				return ""
			}
			return "T." + codegen.BuildScalarTokens(canonical).Symbol
		},
	}
	rendered := r.Render(inlineSchema(schema, aliases), indent)
	if r.UsesJSONObject {
		return "unknown"
	}
	return rendered
}

// inlineSchema copies a narrowed schema with each node that names a type
// ({"$ts": name}) replaced by the schema the name stands for, and every
// description removed.
func inlineSchema(schema any, aliases map[string]any) any {
	switch s := schema.(type) {
	case map[string]any:
		if name, ok := s[behaviortypes.RefKey].(string); ok {
			alias, ok := aliases[name]
			if !ok {
				// A type of the narrowing's own (<Base>Fields) that orm.ts
				// does not declare.
				return true
			}
			inlined := inlineSchema(alias, aliases)
			if nullable, _ := s["nullable"].(bool); nullable {
				return map[string]any{"anyOf": []any{inlined, map[string]any{"type": "null"}}}
			}
			return inlined
		}
		out := make(map[string]any, len(s))
		for key, value := range s {
			if key == "description" {
				continue
			}
			if key == "properties" {
				if properties, ok := value.(map[string]any); ok {
					copied := make(map[string]any, len(properties))
					for name, property := range properties {
						copied[name] = inlineSchema(property, aliases)
					}
					out[key] = copied
					continue
				}
			}
			out[key] = inlineSchema(value, aliases)
		}
		return out
	case []any:
		out := make([]any, len(s))
		for i, each := range s {
			out[i] = inlineSchema(each, aliases)
		}
		return out
	}
	return schema
}

// RulesLayout is the layout document as orm.ts embeds it: JSON, which is a
// TypeScript object literal, indented under its declaration.
func (o *ORMInfo) RulesLayout() (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(o.Rules); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}
