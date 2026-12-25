package verify

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// checkShare checks a DB schema's @shareLinks and @invitations classes, its
// marks of a guest and its @mentions declarations (#1360, #1348), once the
// expansions added their fields. ir.Schema.Validate holds what each
// declaration decides alone.
func checkShare(schema *ir.Schema, in Input, r *Result) {
	checkAccessTable(schema, in, "@shareLinks", func(td *ir.TypeDef) bool { return td.ShareLinks != nil }, r)
	checkAccessTable(schema, in, "@invitations", func(td *ir.TypeDef) bool { return td.Invitations != nil }, r)
	if schema.Kind != ir.SchemaKindDB {
		for _, td := range schema.MentionsTables() {
			r.errorf(td.Owner, "@mentions on %s: it is a table's, and %s is a %s service; declare it on the table, in the DB service's schema", td.Name, schema.Name, schema.Kind)
		}
		return
	}
	if td := schema.InvitationsTable(); td != nil {
		checkInvitations(schema, td, r)
	}
	checkGuests(schema, r)
	checkMentions(schema, in, r)
}

// checkInvitations holds an @invitations class to the user model that
// claims one: the address a user signs in with and confirms, a user named
// by a UUID as an audience names principals, and, in a schema with tenants,
// a membership that can say the person is a guest. Without that mark, the
// membership a claim makes would open every row shared with everyone.
func checkInvitations(schema *ir.Schema, td *ir.TypeDef, r *Result) {
	user := schema.UserTable()
	if user == nil {
		r.errorf(td.Owner, "@invitations on %s: an invitation is claimed by the user who confirms its address, and %s declares no User table; implement User on the table of users (D50)", td.Name, schema.Name)
		return
	}
	if key := keyScalar(user); key != "Identity.UUID" {
		r.errorf(td.Owner, "@invitations on %s: an audience names principals by their ids, so %s's key must be an Identity.UUID, and it is %s", td.Name, user.Name, key)
	}
	if login := fieldNamed(user, user.User.Login); login != nil && !ir.IsEmailScalar(login.TypeRef.Name) {
		r.errorf(td.Owner, "@invitations on %s: an invitation is claimed by the user whose confirmed address it names, so %s's login must be a %s, and it is %s", td.Name, user.Name, ir.EmailScalar, login.TypeRef.Name)
	}
	if members := schema.TenantMembersTable(); members != nil && !members.TenantMembers.Guests {
		r.errorf(td.Owner, "@invitations on %s: a person who claims an invitation to a row of a tenant they are no member of joins it as a guest, and %s's memberships mark none, so they would see every row shared with everyone; declare @tenantMembers({ guests: true }) on %s", td.Name, schema.Name, members.Name)
	}
}

// checkGuests refuses a User table whose guest flag marks nobody: in a
// schema that opens rows to outsiders, a boolean guest the trait does not
// name reads as if it kept its user from what everyone sees.
func checkGuests(schema *ir.Schema, r *Result) {
	user := schema.UserTable()
	if user == nil || user.User.Guest != "" {
		return
	}
	opens := schema.InvitationsTable() != nil || schema.ShareLinksTable() != nil ||
		slices.ContainsFunc(schema.AudienceTables(), func(td *ir.TypeDef) bool { return td.Audience.Public })
	if fd := fieldNamed(user, "guest"); opens && fd != nil && fd.TypeRef.Name == "boolean" {
		r.errorf(user.Owner, "%s.guest: the User trait does not name the field, so it marks no caller a guest; name it (User<{ login: %q; guest: \"guest\" }>), or rename the field", user.Name, user.User.Login)
	}
}

// checkUserGuest checks the field the User trait's guest names (#1360): one
// boolean that every row has, false unless a write says so.
func checkUserGuest(td *ir.TypeDef, r *Result) {
	if td.User.Guest == "" {
		return
	}
	guest := fieldNamed(td, td.User.Guest)
	switch {
	case guest == nil:
		r.errorf(td.Owner, "%s: the User trait's guest %q is not a field of %s", td.Name, td.User.Guest, td.Name)
	case guest.TypeRef.Name != "boolean" || guest.TypeRef.IsArray || guest.TypeRef.IsMap:
		r.errorf(td.Owner, "%s.%s: the User trait's guest must be a boolean, and it is %s", td.Name, guest.Name, typeRefString(guest.TypeRef))
	case !guest.Required || guest.Default == nil || *guest.Default != "false":
		r.errorf(td.Owner, "%s.%s: the User trait's guest must be required and false by default, so that each user is one or not; declare %s: Default<boolean, false>", td.Name, guest.Name, guest.Name)
	}
}

// checkShareAudience holds an @audience's public and links to the database
// (#1360): the class links names, a key a link and an invitation can name,
// and the same options on the table a row inherits from.
func checkShareAudience(schema *ir.Schema, td *ir.TypeDef, fail func(string, ...any)) {
	a := td.Audience
	if a.Links != "" {
		if links := schema.Types[a.Links]; links == nil || links.ShareLinks == nil {
			fail("links names %s, which is no @shareLinks class of %s; mark the class whose rows are the links @shareLinks()", a.Links, schema.Name)
		}
		if key := oneKey(td); key == nil || key.TypeRef.Name != "Identity.UUID" {
			fail("links opens a row by its key, which must be one Identity.UUID")
		}
	}
	if a.InheritFrom == "" {
		return
	}
	relation := fieldNamed(td, a.InheritFrom)
	if relation == nil || relation.Relation == nil {
		return // checkAudience names it
	}
	parent := schema.Types[relation.Relation.Type]
	if parent == nil || parent.Audience == nil {
		return
	}
	if parent.Audience.Public != a.Public {
		with, without := td.Name, parent.Name
		if parent.Audience.Public {
			with, without = without, with
		}
		fail("inheritFrom %s is a relation to %s, and %s's rows may be public while %s's may not; a row that inherits holds its parent's audience, so give both public: true, or neither (#1360)", a.InheritFrom, parent.Name, with, without)
	}
	if parent.Audience.Links != a.Links {
		say := func(links string) string {
			if links == "" {
				return "no links"
			}
			return "links " + links
		}
		fail("inheritFrom %s is a relation to %s, whose @audience has %s, and this one has %s; a link to a row opens the rows that inherit from it, so give both the same (#1360)", a.InheritFrom, parent.Name, say(parent.Audience.Links), say(a.Links))
	}
}

// checkMentions checks each @mentions declaration (#1348): a plain table of
// one key with a RichText field, whose rows say who wrote them, so nobody
// is told of their own mention; the people, a table whose rows a document's
// mention can name as a principal; the queue; and the notifier the queue's
// worker hands each message.
func checkMentions(schema *ir.Schema, in Input, r *Result) {
	tables := schema.MentionsTables()
	if len(tables) == 0 {
		return
	}
	bases := codegen.BaseTypeNames(schema)
	filled := map[string]string{}
	for _, td := range tables {
		if !checkRowFeatureTable(schema, in, td, "@mentions", ir.MentionsTypeName(td.Name), ir.OriginMentions, bases, r) {
			continue
		}
		fail := func(format string, args ...any) {
			r.errorf(td.Owner, "@mentions on %s: %s", td.Name, fmt.Sprintf(format, args...))
		}
		if !slices.ContainsFunc(td.Fields, func(fd *ir.FieldDef) bool { return fd.IsRichText() }) {
			fail("%s has no RichText field, and a mention is a part of a document (#1348)", td.Name)
		}
		for _, name := range []string{sqlutil.AuditCreatedBy, sqlutil.AuditUpdatedBy} {
			if fd := fieldNamed(td, name); fd == nil || fd.TypeRef.Name != "Identity.UUID" || fd.TypeRef.IsArray {
				fail("%s declares no %s as an Identity.UUID, which says who wrote a mention, so that nobody is told of their own; declare createdBy and updatedBy", td.Name, name)
			}
		}
		people := schema.Types[td.Mentions.People]
		switch {
		case people == nil || !plainTable(people) || bases[people.Name]:
			fail("people names %s, which is no table of %s; name the table whose rows a document mentions, as User", td.Mentions.People, schema.Name)
		case oneKey(people) == nil || oneKey(people).TypeRef.Name != "Identity.UUID":
			fail("people names %s, whose key is not one Identity.UUID, and a notification names its recipient by one", people.Name)
		}
		checkFilledQueue(schema, td, "@mentions", "queue", td.Mentions.Queue, ir.OriginMentions, ir.MentionQueueFields, r)
		if q := schema.Types[td.Mentions.Queue]; q != nil && q.Queue != nil && (q.Queue.Key != "" || len(q.Queue.Keys) > 0 || q.Queue.OnDuplicate != "") {
			fail("queue names %s, which keeps one waiting message for a key, and a second write's people would take the first's place; declare it with no key", td.Mentions.Queue)
		}
		if other := filled[td.Mentions.Queue]; other != "" {
			fail("queue names %s, which @mentions on %s names too; declare a queue for each, so one table's backlog holds back no other's", td.Mentions.Queue, other)
		}
		filled[td.Mentions.Queue] = td.Name
		if slices.ContainsFunc(td.Events, func(e *ir.EventDef) bool { return e != nil && e.Kind == ir.MentionEventKind(td.Name) }) {
			fail("it raises the event %s, which an @event of %s declares too; rename that event", ir.MentionEventKind(td.Name), td.Name)
		}
	}
	var missing []string
	for _, part := range ir.NotifierRequiredParts {
		if !slices.ContainsFunc(sortedTypeNames(schema.Types), func(name string) bool {
			td := schema.Types[name]
			return td != nil && td.Notifier != nil && td.Notifier.Part == part
		}) {
			missing = append(missing, `@notifier("`+part+`")`)
		}
	}
	if len(missing) == len(ir.NotifierRequiredParts) {
		// Some and not all is checkNotifications' own refusal.
		r.errorf(tables[0].Owner, "@mentions on %s: the notifier tells the people a document mentions, and %s declares none; declare an empty class for each of %s (D153)", tables[0].Name, schema.Name, strings.Join(missing, ", "))
	}
}
