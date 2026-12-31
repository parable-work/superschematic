package verify

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// checkNotifications checks a schema's events, notifier classes and
// channel identities (D153), once the notifications expansion filled the
// classes' fields.
//
// An @event is a DB table's: its payload and title name fields of the
// table, none of them Secret<T> or Encrypted<T>. A @notifier part is
// declared once, the dispatch part on a @queue class and every other on a
// table, and a @channelIdentities class once, a table. Each declares no
// fields, which the expansion fills. A schema that declares any of them
// declares the parts routing and sending write
// (ir.NotifierRequiredParts). The notifier runs on Postgres, SQLite and D1
// in TypeScript (D189), and the Go and Rust outputs refuse it on every
// dialect (go_features.go, rust_features.go).
func checkNotifications(schema *ir.Schema, in Input, r *Result) {
	if !schema.UsesNotifications() {
		return
	}
	var first *ir.TypeDef
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td == nil {
			continue
		}
		if len(td.Events) > 0 || td.Notifier != nil || td.ChannelIdentities != nil {
			if first == nil {
				first = td
			}
		}
		checkEvents(schema, td, r)
	}
	if schema.Kind != ir.SchemaKindDB {
		r.errorf(first.Owner, "%s: events, the notifier's tables and channel identities are a DB service's, and %s is a %s service (D153)", first.Name, schema.Name, schema.Kind)
		return
	}
	parts := map[string]*ir.TypeDef{}
	var identities *ir.TypeDef
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td == nil || (td.Notifier == nil && td.ChannelIdentities == nil) {
			continue
		}
		decorator := "@channelIdentities"
		if td.Notifier != nil {
			decorator = `@notifier("` + td.Notifier.Part + `")`
			if other := parts[td.Notifier.Part]; other != nil {
				r.errorf(td.Owner, "%s marks %s and %s; a schema has one", decorator, other.Name, td.Name)
				continue
			}
			parts[td.Notifier.Part] = td
		} else {
			if identities != nil {
				r.errorf(td.Owner, "%s marks %s and %s; a schema has one", decorator, identities.Name, td.Name)
				continue
			}
			identities = td
		}
		queue := td.Notifier != nil && td.Notifier.Part == ir.NotifierDispatch
		switch {
		case queue && td.Queue == nil:
			r.errorf(td.Owner, "%s on %s: the dispatch part is the notifier's queue; mark the class @queue() too", decorator, td.Name)
		case !queue && (td.Role != ir.RoleDBTable || td.Queue != nil):
			r.errorf(td.Owner, "%s on %s: the class is a table of the database, and no queue", decorator, td.Name)
		case td.Audience != nil || td.RowReferences != nil || td.Attachments != nil || len(td.TableBehaviors()) > 0:
			r.errorf(td.Owner, "%s on %s: the class is the notifier's own, and takes no @audience, @references, @attachments or behavior", decorator, td.Name)
		}
		for _, fd := range td.Fields {
			if fd != nil && fd.Origin != ir.OriginNotifications {
				r.errorf(td.Owner, "%s on %s: the class declares %s, and the build fills its fields; leave the class empty", decorator, td.Name, fd.Name)
				break
			}
		}
	}
	var missing []string
	for _, part := range ir.NotifierRequiredParts {
		if parts[part] == nil {
			missing = append(missing, `@notifier("`+part+`")`)
		}
	}
	if len(missing) > 0 {
		r.errorf(first.Owner, "%s uses the notifier (D153), and declares no %s: routing and sending an event write each; declare an empty class for each", schema.Name, strings.Join(missing, ", "))
	}
	if routes := parts[ir.NotifierRoutes]; routes != nil && routes.SeedRows != nil {
		checkNotificationRouteSeeds(schema, in, routes, r)
	}
}

// checkNotificationRouteSeeds holds every @seedRows row on a
// @notifier("routes") table to the database's declared event kinds,
// tables, and subject paths (#808):
//   - eventKind must be "*" or a declared event kind of schema
//     (registry.Registry.EventKinds);
//   - subjectTable, when non-empty, must name a declared table of schema;
//   - each { path } recipient (and escalation step recipient) must resolve
//     on the subject table through walkSubjectPath, allowing a to-one
//     relation's field name or <relation>Id key member on the last step;
//   - each { seat } recipient must name a seat of the subject table's
//     Seats (#825, checkSeatRecipient).
func checkNotificationRouteSeeds(schema *ir.Schema, in Input, routes *ir.TypeDef, r *Result) {
	declared := in.registry().EventKinds(schema)
	allKinds := map[string]bool{}
	tablesByKind := map[string][]string{}
	var kindList []string
	for _, entry := range declared {
		if !allKinds[entry.Kind] {
			allKinds[entry.Kind] = true
			kindList = append(kindList, entry.Kind)
		}
		if entry.Table != "" && !slices.Contains(tablesByKind[entry.Kind], entry.Table) {
			tablesByKind[entry.Kind] = append(tablesByKind[entry.Kind], entry.Table)
		}
	}
	db := &tableDatabase{name: schema.Name, schema: schema}
	dbOK := db.model() == nil

	for i, row := range routes.SeedRows.Rows {
		owner := fmt.Sprintf("%s: @seedRows row %d", routes.Name, i)
		eventKind := ""
		if raw, given := row["eventKind"]; given && raw != nil {
			if s, ok := raw.(string); ok {
				eventKind = s
				if s != "*" && !allKinds[s] {
					listed := "the database declares none"
					if len(kindList) > 0 {
						listed = strings.Join(kindList, ", ")
					}
					r.errorf(routes.Owner, "%s: eventKind %q is no declared event kind of %s; name \"*\" or a declared event kind (%s)", owner, s, schema.Name, listed)
				}
			}
		}

		var subjectModel *sqlutil.TableModel
		var subjectSource *ir.TypeDef
		if raw, given := row["subjectTable"]; given && raw != nil {
			if subject, ok := raw.(string); ok && subject != "" {
				subjectSource = schema.Types[subject]
				if subjectSource == nil || subjectSource.Role != ir.RoleDBTable || subjectSource.Queue != nil || subjectSource.Projection != nil || subjectSource.JsonField {
					r.errorf(routes.Owner, "%s: subjectTable %q is no table of %s", owner, subject, schema.Name)
					subjectSource = nil
				} else if dbOK {
					subjectModel = db.tables[subject]
				}
			}
		} else if eventKind != "" && eventKind != "*" && len(tablesByKind[eventKind]) == 1 {
			inferred := tablesByKind[eventKind][0]
			if dbOK {
				subjectModel = db.tables[inferred]
			}
			subjectSource = schema.Types[inferred]
		}

		checkSpecs := func(where string, raw any) {
			list, ok := raw.([]any)
			if !ok {
				return
			}
			for _, item := range list {
				spec, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if rawSeat, hasSeat := spec["seat"]; hasSeat {
					checkSeatRecipient(routes, owner, where, subjectSource, rawSeat, r)
					continue
				}
				rawPath, hasPath := spec["path"]
				if !hasPath {
					continue
				}
				path, ok := rawPath.(string)
				if !ok || strings.TrimSpace(path) == "" {
					r.errorf(routes.Owner, "%s: %s names an empty recipient path", owner, where)
					continue
				}
				if subjectModel != nil && subjectSource != nil {
					walkSubjectPath(routes.Owner, owner, where, db, subjectModel, subjectSource, path, subjectPathMode{allowRelationField: true}, r)
				}
			}
		}
		checkSpecs("recipients", row["recipients"])
		if steps, ok := row["escalation"].([]any); ok {
			for _, stepItem := range steps {
				if step, ok := stepItem.(map[string]any); ok {
					checkSpecs("escalation", step["recipients"])
				}
			}
		}
	}
}

// checkSeatRecipient holds a seeded route's { seat } recipient to a seat
// of the route's subject table's Seats (#825): its subjectTable, or the
// one table that declares its event kind. A route of no table names no
// seat, since every table's events would reach it.
func checkSeatRecipient(routes *ir.TypeDef, owner, where string, subject *ir.TypeDef, raw any, r *Result) {
	seat, ok := raw.(string)
	if !ok || strings.TrimSpace(seat) == "" {
		r.errorf(routes.Owner, "%s: %s names an empty seat", owner, where)
		return
	}
	if subject == nil {
		r.errorf(routes.Owner, "%s: %s names seat %q, a seat of the route's subjectTable, and the route names none", owner, where, seat)
		return
	}
	if problem := seatProblem(subject, seat); problem != "" {
		r.errorf(routes.Owner, "%s: %s names seat %q, %s", owner, where, seat, problem)
	}
}

// checkEvents holds td's @event declarations to its fields. The payload and
// the title go into each recipient's notice, and from there to its channels
// and to an agent's run, so neither names a secret field.
func checkEvents(schema *ir.Schema, td *ir.TypeDef, r *Result) {
	for _, event := range td.Events {
		if event == nil {
			continue
		}
		fail := func(format string, args ...any) {
			r.errorf(td.Owner, "@event %s on %s: "+format, append([]any{event.Kind, td.Name}, args...)...)
		}
		if td.Role != ir.RoleDBTable || td.Queue != nil || td.Projection != nil {
			fail("an event is raised by a row of a table of the database, and %s is none", td.Name)
			continue
		}
		if keyScalar(td) == "" || keyCount(td) != 1 {
			fail("%s has no single key field, which a notice names its record by", td.Name)
		}
		for _, field := range event.Payload {
			switch fd := fieldNamed(td, field); {
			case fd == nil:
				fail("payload names %s, which is no field of %s", field, td.Name)
			case fd.Secret:
				fail("payload names %s, which is %s, and each recipient's notice carries the payload; leave it out", field, secretType(fd))
			}
		}
		if event.Title != "" {
			switch fd := fieldNamed(td, event.Title); {
			case fd == nil:
				fail("title %s is no field of %s", event.Title, td.Name)
			case fd.Secret:
				fail("title %s is %s, and each recipient's notice shows its title; name another field", event.Title, secretType(fd))
			}
		}
		if event.Raise != nil {
			checkEventRaise(schema, td, event, r)
		}
	}
}

// checkEventRaise checks an @event's raise (#824) as an @enqueueOnChange's
// fields and conditions are checked (checkChangeFilter), and that the
// schema has the notifier's dispatch queue, which the trigger puts the
// raise step on.
func checkEventRaise(schema *ir.Schema, td *ir.TypeDef, event *ir.EventDef, r *Result) {
	where := fmt.Sprintf("@event %s on %s: raise", event.Kind, td.Name)
	if err := ir.CheckEventRaise(event.Raise); err != nil {
		r.errorf(td.Owner, "%s %v", where, err)
		return
	}
	dispatch := false
	for _, other := range schema.Types {
		if other != nil && other.Notifier != nil && other.Notifier.Part == ir.NotifierDispatch && other.Queue != nil {
			dispatch = true
		}
	}
	if !dispatch {
		r.errorf(td.Owner, `%s puts a raise step on the notifier's dispatch queue, and %s declares none; declare @queue() @notifier("dispatch") on an empty class`, where, schema.Name)
	}
	columns := enqueueColumns(schema, td, sqlutil.ScalarSQLTypes(schema))
	checkChangeFilter(schema, td, where, "raise the event", event.Raise.Fields, event.Raise.When, columns, r)
}

// keyCount is how many key fields td has.
func keyCount(td *ir.TypeDef) int {
	n := 0
	for _, fd := range td.Fields {
		if fd != nil && fd.Key {
			n++
		}
	}
	return n
}
