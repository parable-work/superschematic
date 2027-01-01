package registry

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// notificationDecorators returns the decorators of events, notifications
// and channels (D153), each from @superschematic/db and only in DB schemas:
// @event on a table, repeated per kind; @notifier("<part>") on each class
// that is one of the notifier's tables; and @channelIdentities on the class
// that is the table of channel identities. Apply reads each declaration's
// shape; ir.Schema.Validate checks what the declaration alone decides, and
// the loader's verification pass checks it against the fields and the
// tables.
func notificationDecorators() []DecoratorSpec {
	return []DecoratorSpec{
		{
			Name: "event", Packages: []string{pkgDB}, Target: TargetType,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				event, err := eventOf(n.Type.Name, args)
				if err != nil {
					return err
				}
				n.Type.Events = append(n.Type.Events, event)
				return nil
			},
		},
		{
			Name: "notifier", Packages: []string{pkgDB}, Target: TargetType, externalSource: true,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if n.Type.Notifier != nil {
					return fmt.Errorf("a class takes one @notifier")
				}
				shape := fmt.Sprintf("@notifier(part), part one of %s", strings.Join(ir.NotifierParts, ", "))
				if len(args) != 1 {
					return fmt.Errorf("@notifier on %s takes one argument: %s", n.Type.Name, shape)
				}
				part, ok := args[0].(string)
				if !ok || !slices.Contains(ir.NotifierParts, part) {
					return ArgErrorf(0, "@notifier on %s: %v is no part of the notifier: %s", n.Type.Name, args[0], shape)
				}
				n.Type.Notifier = &ir.NotifierDef{Part: part}
				return nil
			},
		},
		{
			Name: "channelIdentities", Packages: []string{pkgDB}, Target: TargetType, externalSource: true,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if len(args) != 0 {
					return fmt.Errorf("@channelIdentities on %s takes no arguments: the loader fills the class's fields", n.Type.Name)
				}
				n.Type.ChannelIdentities = &ir.ChannelIdentitiesDef{}
				return nil
			},
		},
	}
}

// eventOf reads @event<T>({ kind, payload?, title?, urgency?, description?, raise? })
// on the class named typeName.
func eventOf(typeName string, args []any) (*ir.EventDef, error) {
	const shape = "@event<T>({ kind, payload?, title?, urgency?, description?, raise? })"
	if len(args) != 1 {
		return nil, fmt.Errorf("@event on %s takes one options object: %s", typeName, shape)
	}
	obj, ok := args[0].(map[string]any)
	if !ok {
		return nil, ArgErrorf(0, "@event on %s takes an options object: %s", typeName, shape)
	}
	event := &ir.EventDef{}
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		value := obj[key]
		if key == "payload" {
			list, ok := value.([]any)
			if !ok {
				return nil, ArgErrorf(0, "@event on %s: payload is a list of the table's fields, as [\"title\", \"priority\"]", typeName)
			}
			for _, item := range list {
				name, ok := item.(string)
				if !ok || name == "" {
					return nil, ArgErrorf(0, "@event on %s: payload lists fields by name; got %v", typeName, item)
				}
				event.Payload = append(event.Payload, name)
			}
			continue
		}
		if key == "raise" {
			raise, err := eventRaiseOf(value)
			if err != nil {
				return nil, ArgErrorf(0, "@event on %s: raise %v", typeName, err)
			}
			event.Raise = raise
			continue
		}
		text, ok := value.(string)
		if !ok || strings.TrimSpace(text) == "" {
			return nil, ArgErrorf(0, "@event on %s: %s is a non-empty string; got %v", typeName, key, value)
		}
		switch key {
		case "kind":
			event.Kind = text
		case "title":
			event.Title = text
		case "urgency":
			event.Urgency = text
		case "description":
			event.Description = text
		default:
			return nil, ArgErrorf(0, "@event on %s has no option %q; it takes kind, payload, title, urgency, description and raise", typeName, key)
		}
	}
	if event.Kind == "" {
		return nil, ArgErrorf(0, "@event on %s needs a kind: %s", typeName, shape)
	}
	return event, nil
}

// eventRaiseOf reads an @event's raise: { on, fields?, when? }, the
// options of @enqueueOnChange of the same names (#824).
func eventRaiseOf(value any) (*ir.EventRaise, error) {
	obj, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf(`is an options object: { on: ["insert", "update"], fields?, when? }`)
	}
	raise := &ir.EventRaise{}
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		var err error
		switch value := obj[key]; key {
		case "on":
			if raise.On, err = stringList(value); err != nil {
				return nil, fmt.Errorf(`on is a list of the writes that raise the event, "insert" and "update": %v`, err)
			}
		case "fields":
			if raise.Fields, err = stringList(value); err != nil {
				return nil, fmt.Errorf("fields is a list of the table's fields whose change raises the event: %v", err)
			}
		case "when":
			if raise.When, err = enqueueConditions(value); err != nil {
				return nil, fmt.Errorf("when: %v", err)
			}
		default:
			return nil, fmt.Errorf("has no option %q; it takes on, fields and when", key)
		}
	}
	if err := ir.CheckEventRaise(raise); err != nil {
		return nil, err
	}
	// The writes in their one order, so every form writes them alike.
	sort.SliceStable(raise.On, func(i, j int) bool {
		return slices.Index(ir.EventRaiseWrites(), raise.On[i]) < slices.Index(ir.EventRaiseWrites(), raise.On[j])
	})
	return raise, nil
}

// notificationsFeature is the notifier as a runtime feature (D159): an API
// whose databases use it (ir.Schema.UsesNotifications) needs a channel
// adapter, so the stack refuses an environment that runs such an API with
// no channel slot set.
func notificationsFeature() RuntimeFeature {
	return RuntimeFeature{
		Name:      "notifications",
		Interface: ir.RuntimeChannel,
		Uses: func(in RuntimeFeatureInput) bool {
			if in.API.UsesNotifications() {
				return true
			}
			for _, db := range in.Databases {
				if db.UsesNotifications() {
					return true
				}
			}
			return false
		},
	}
}

// emailConfirmationFeature is @userSessions({ emailConfirmation }) as a
// runtime feature (#815): its code goes out through an email channel, so
// the stack refuses an environment that runs such an API with no channel
// provider of channelKind "email" configured.
func emailConfirmationFeature() RuntimeFeature {
	return RuntimeFeature{
		Name:        "email confirmation",
		Interface:   ir.RuntimeChannel,
		ChannelKind: "email",
		Uses: func(in RuntimeFeatureInput) bool {
			for _, set := range in.API.OperationSets {
				if set != nil && set.UserSessions != nil && set.UserSessions.EmailConfirmation != "" {
					return true
				}
			}
			return false
		},
	}
}

var notLowerAlphanumeric = regexp.MustCompile(`[^a-z0-9]+`)

// BehaviorStorageKey is a behavior's name as a type anchor's columns begin
// with it: lowercased, each run of other characters one underscore
// (Workflow: workflow; acme.Rating: acme_rating).
func BehaviorStorageKey(behavior string) string {
	return strings.Trim(notLowerAlphanumeric.ReplaceAllString(strings.ToLower(behavior), "_"), "_")
}

// BehaviorUseMember is the name a behavior use's operations and events sit
// under (D103, D104): its anchor field for a field use, or the behavior's
// storage key in camel case for a use anchored on the type (Recurrence:
// recurrence; Comments: comments; acme.Rating: acmeRating).
func BehaviorUseMember(use ir.BehaviorRef) string {
	if use.FieldAnchored() {
		return use.Field
	}
	return codegen.ToCamelCase(BehaviorStorageKey(use.Name))
}

// DeclaredEventKind is an event kind a DB schema declares (D153, D104,
// #808): an @event on a table, a behavior use's <member>.<kind> (both its
// declaration's events and table events its config turns on, UseEvents),
// reference.cleared on a @references table (D154), <table>.mentioned on a
// @mentions one (#1348), or channel.down on a
// schema that uses the notifier. Table is the type name of the table that
// raises it, or empty for an event of no record (channel.down).
type DeclaredEventKind struct {
	Kind  string
	Table string
}

// EventKinds returns the event kinds schema declares, sorted by kind then
// table, each (kind, table) once (#808). It unifies @event declarations
// (ir.Schema.EventTables) and each table's behavior uses' <member>.<kind>
// (UseEvents), plus reference.cleared on @references tables,
// <table>.mentioned on @mentions ones and
// channel.down when the schema uses the notifier.
func (r *Registry) EventKinds(schema *ir.Schema) []DeclaredEventKind {
	if schema == nil {
		return nil
	}
	seen := map[DeclaredEventKind]bool{}
	var out []DeclaredEventKind
	add := func(kind, table string) {
		if kind == "" {
			return
		}
		entry := DeclaredEventKind{Kind: kind, Table: table}
		if seen[entry] {
			return
		}
		seen[entry] = true
		out = append(out, entry)
	}
	for _, td := range schema.EventTables() {
		for _, event := range td.Events {
			if event != nil {
				add(event.Kind, td.Name)
			}
		}
	}
	names := slices.Sorted(maps.Keys(schema.Types))
	for _, name := range names {
		td := schema.Types[name]
		if td == nil || td.Role != ir.RoleDBTable || td.Queue != nil || td.Projection != nil || td.JsonField {
			continue
		}
		if r != nil {
			for _, use := range td.TableBehaviors() {
				behavior, ok := r.Behavior(use.Name)
				if !ok {
					continue
				}
				member := BehaviorUseMember(use)
				for _, event := range UseEvents(behavior, use.Config) {
					add(member+"."+event.Kind, td.Name)
				}
			}
		}
		if td.RowReferences != nil {
			add("reference.cleared", td.Name)
		}
		if td.Mentions != nil {
			add(ir.MentionEventKind(td.Name), td.Name)
		}
	}
	if schema.UsesNotifications() {
		add("channel.down", "")
	}
	if schema.UsesModeration() {
		add("moderation.restricted", "")
		add("moderation.reportResolved", "")
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Table < out[j].Table
	})
	return out
}
