// Package notifications expands a DB schema's notifier declarations
// (D153) into ordinary fields, as the access expansion does for the grants
// table: the fields of each class marked @notifier("<part>") and of the
// class marked @channelIdentities, when it declares none. The sql, orm and
// types generators emit the result as any table's or queue's.
//
// It runs before the verification pass, so the pass reads the added fields
// as the class's own. Every field it adds carries ir.OriginNotifications,
// so the schema writer can skip it and write the declaration instead.
package notifications

import (
	"github.com/parable-work/superschematic/internal/loader/fielddef"
	ir "github.com/parable-work/superschematic/ir"
)

// Scalars the added fields use.
const (
	uuidScalar          = "Identity.UUID"
	dateTimeScalar      = "Temporal.DateTime"
	int64Scalar         = "Generic.Int64"
	jsonScalar          = "Generic.JSON"
	timeScalar          = "Temporal.Time"
	localDateTimeScalar = "Temporal.LocalDateTime"
	timeZoneScalar      = "Temporal.TimeZone"
	ruleScalar          = "Temporal.RecurrenceRule"
)

// Options are what the expansion reads from the database's config.
type Options struct {
	// EncryptFields reports a database whose outputs.sql.encryption names
	// its field keys (D85): a push device's token is then Encrypted<string>
	// (#932).
	EncryptFields bool
}

// Expand fills the fields of every notifier class and of the channel
// identities class that declares none. It returns the scalar names the
// added fields use, so the caller can hydrate any the schema did not
// already reference.
func Expand(schema *ir.Schema, opts ...Options) []string {
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	used := false
	for _, name := range sortedTypes(schema) {
		td := schema.Types[name]
		if td == nil || len(td.Fields) > 0 {
			continue
		}
		var fields []*ir.FieldDef
		var indexes []ir.IndexDef
		switch {
		case td.ChannelIdentities != nil:
			fields, indexes = identityFields()
		case td.Notifier != nil:
			fields, indexes = partFields(td.Notifier.Part, td.Queue != nil, o)
		}
		if fields == nil {
			continue
		}
		fill(td, fields, indexes)
		used = true
	}
	if !used {
		return nil
	}
	scalars := []string{uuidScalar, dateTimeScalar, int64Scalar, jsonScalar, timeScalar, localDateTimeScalar, timeZoneScalar, ruleScalar}
	for _, name := range scalars {
		if schema.Scalars[name] == nil {
			schema.Scalars[name] = &ir.ScalarDef{Name: name}
		}
	}
	return scalars
}

// ExpandExternal fills the notifier's classes of another service the schema
// reads (a DB dependency's, which a @source view names), as the
// dependency's own load fills them, so a view may hold their fields.
func ExpandExternal(types map[string]*ir.TypeDef) {
	for _, td := range types {
		if td == nil || len(td.Fields) > 0 {
			continue
		}
		switch {
		case td.ChannelIdentities != nil:
			fields, indexes := identityFields()
			fill(td, fields, indexes)
		case td.Notifier != nil:
			if fields, indexes := partFields(td.Notifier.Part, td.Queue != nil, Options{}); fields != nil {
				fill(td, fields, indexes)
			}
		}
	}
}

func fill(td *ir.TypeDef, fields []*ir.FieldDef, indexes []ir.IndexDef) {
	for _, fd := range fields {
		fd.Origin = ir.OriginNotifications
	}
	for i := range indexes {
		indexes[i].Origin = ir.OriginNotifications
	}
	td.Fields = fields
	td.Indexes = append(td.Indexes, indexes...)
}

// partFields are the fields and indexes of the notifier's part. The
// dispatch part is a @queue class; every other part a table, whose key
// the fields begin with. A part of the wrong role gets no fields, which
// the verification pass refuses.
func partFields(part string, queue bool, o Options) ([]*ir.FieldDef, []ir.IndexDef) {
	if (part == ir.NotifierDispatch) != queue {
		return nil, nil
	}
	switch part {
	case ir.NotifierInbox:
		return inboxFields()
	case ir.NotifierDeliveries:
		return deliveryFields()
	case ir.NotifierRoutes:
		return routeFields()
	case ir.NotifierPreferences:
		return preferenceFields()
	case ir.NotifierSubscriptions:
		return subscriptionFields()
	case ir.NotifierChannelTrust:
		return trustFields()
	case ir.NotifierReplies:
		return replyFields()
	case ir.NotifierDispatch:
		return dispatchFields(), nil
	case ir.NotifierPushDevices:
		return pushDeviceFields(o.EncryptFields)
	}
	return nil, nil
}

// pushDeviceFields are a push device's (#932): the principal it wakes for,
// its push service, its token, sealed at rest when the database encrypts
// fields (D85), the token's hash, which finds it registered again, the
// hash of the wake capability that rotates it, what the client attested
// of its key, the session it was registered under, and whether and why it
// was revoked. The token is optional so the Go runtime can insert the row
// and seal the token through the repository in the same transaction.
func pushDeviceFields(encrypt bool) ([]*ir.FieldDef, []ir.IndexDef) {
	zero := "0"
	token := fielddef.Optional(ir.PushDeviceTokenField, "string", "The device's push token, or the opaque handle a blind push gateway issued for it: the one value a wake adapter's deviceHandle carries.")
	token.EncryptedAtRest = encrypt
	token.Secret = encrypt
	return []*ir.FieldDef{
		fielddef.Key(),
		fielddef.Required(ir.PushDevicePrincipalField, uuidScalar, "The user the device wakes for."),
		fielddef.Required(ir.PushDevicePlatformField, "string", "The push service: apns, fcm or webpush."),
		token,
		fielddef.Required(ir.PushDeviceTokenHashField, "string", "The SHA-256 of the token in hex, which finds a token registered again."),
		fielddef.Optional(ir.PushDeviceWakeCapabilityHashField, "string", "The SHA-256 in hex of the opaque wake capability the registration answered once, which rotates the device's token."),
		fielddef.Optional(ir.PushDeviceKeyAttestationField, jsonScalar, "What the client attested of its device key, as it sent it."),
		fielddef.Optional(ir.PushDeviceSessionField, "string", "The session the device was registered under; signing it out revokes the device."),
		fielddef.WithDefault(fielddef.Required(ir.PushDeviceLastSeenAtField, dateTimeScalar, "When the client last registered the device."), fielddef.Now()),
		fielddef.WithDefault(fielddef.Required(ir.PushDeviceFailedDeliveriesField, int64Scalar, "How many wakes in a row failed."), &zero),
		fielddef.Optional(ir.PushDeviceRevokedAtField, dateTimeScalar, "When the device stopped taking wakes."),
		fielddef.Optional(ir.PushDeviceRevokedReasonField, "string", "Why: signout, tokenInvalid, failures, evicted, reassigned or user."),
		fielddef.WithDefault(fielddef.Required(ir.PushDeviceCreatedAtField, dateTimeScalar, "When the device was registered."), fielddef.Now()),
	}, []ir.IndexDef{
		{Keys: []string{ir.PushDevicePrincipalField, ir.PushDeviceRevokedAtField}, Name: "active"},
		{Keys: []string{ir.PushDeviceTokenHashField}, Name: "token"},
	}
}

// identityFields are a channel identity's: an address on a channel and
// the principal it resolves to, by kind, table and id, so a party row
// (D157) is one as a user is.
func identityFields() ([]*ir.FieldDef, []ir.IndexDef) {
	unverified := ir.IdentityUnverified
	user := ir.PrincipalUser
	zero := "0"
	falseVal := "false"
	return []*ir.FieldDef{
		fielddef.Key(),
		fielddef.Required(ir.ChannelIdentityKindField, "string", "The kind of address: email, phone or handle."),
		fielddef.Required(ir.ChannelIdentityAddressField, "string", "The address, normalised: an email address in lower case, a phone number as + and its digits, a handle as its adapter writes it."),
		fielddef.WithDefault(fielddef.Required(ir.ChannelIdentityPrincipalKindField, "string", "The kind of principal the address resolves to: user, or party."), &user),
		fielddef.Optional(ir.ChannelIdentityPrincipalTableField, "string", "The table of the party the address resolves to, by its type's name; null for a user."),
		fielddef.Required(ir.ChannelIdentityPrincipalField, uuidScalar, "The principal's id: the user's, or the party row's key."),
		fielddef.WithDefault(fielddef.Required(ir.ChannelIdentityTrustField, "string", "How the address was confirmed: unverified, verified (it replied with the code sent to it) or entered (by hand, at a lower trust)."), &unverified),
		fielddef.Optional(ir.ChannelIdentityVerifiedAtField, dateTimeScalar, "When it was verified or entered."),
		fielddef.Optional(ir.ChannelIdentityCodeHashField, "string", "The SHA-256 of a code sent to the address and not yet answered."),
		fielddef.Optional(ir.ChannelIdentityCodePurposeField, "string", "What the code is for: verify, or reset (a password reset, D81)."),
		fielddef.Optional(ir.ChannelIdentityCodeExpiresAtField, dateTimeScalar, "When the code expires."),
		fielddef.WithDefault(fielddef.Required(ir.ChannelIdentityCodeAttemptsField, int64Scalar, "How many wrong answers the code has had."), &zero),
		fielddef.WithDefault(fielddef.Required(ir.ChannelIdentityCreatedAtField, dateTimeScalar, "When the identity was added."), fielddef.Now()),
		fielddef.Optional(ir.ChannelIdentityRevokedAtField, dateTimeScalar, "When it stopped resolving to its principal."),
		fielddef.Optional(ir.ChannelIdentityOptedOutAtField, dateTimeScalar, "When the address opted out, by a keyword its adapter read (D157): nothing is sent to it after, until it opts in again."),
		fielddef.WithDefault(fielddef.Required(ir.ChannelIdentityLoginOwnedField, "boolean", "Whether this address tracks the user's login email; changing the login revokes it without affecting addresses added separately."), &falseVal),
	}, []ir.IndexDef{
		{Keys: []string{ir.ChannelIdentityKindField, ir.ChannelIdentityAddressField}, Name: "address"},
		{Keys: []string{ir.ChannelIdentityPrincipalField}, Name: "principal"},
	}
}

// inboxFields are a notice's: one per recipient and event, numbered per
// recipient by its reference, the in-app inbox (D153).
func inboxFields() ([]*ir.FieldDef, []ir.IndexDef) {
	unread := ir.NoticeUnread
	user := ir.PrincipalUser
	zero := "0"
	return []*ir.FieldDef{
		fielddef.Key(),
		fielddef.Required("recipient", uuidScalar, "The principal the notice is for."),
		fielddef.WithDefault(fielddef.Required("recipientKind", "string", "Its kind: user, or party."), &user),
		fielddef.Required("reference", int64Scalar, "The notice's number among its recipient's, which a reply names: done 142."),
		fielddef.Required("eventId", uuidScalar, "The event the notice is of; a recipient has one notice of an event."),
		fielddef.Required("eventKind", "string", "The event's kind."),
		fielddef.Required("urgency", "string", "urgent, normal, digest or record."),
		fielddef.Optional("subjectTable", "string", "The table of the record the event is about, by its type's name; null for an event of no record."),
		fielddef.Optional("subjectKey", "string", "The record's key as text."),
		fielddef.Required("title", "string", "What the notice says in a line."),
		fielddef.Optional("body", "string", "What it says beyond its title."),
		fielddef.Optional("payload", jsonScalar, "The event's payload."),
		fielddef.Optional("route", uuidScalar, "The route that named the recipient; null for a notice sent directly."),
		fielddef.WithDefault(fielddef.Required("state", "string", "unread, read, acknowledged or done."), &unread),
		fielddef.WithDefault(fielddef.Required("escalation", int64Scalar, "How many steps of its route's escalation have run."), &zero),
		fielddef.WithDefault(fielddef.Required("createdAt", dateTimeScalar, ""), fielddef.Now()),
		fielddef.Optional("readAt", dateTimeScalar, "When its recipient read it."),
		fielddef.Optional("acknowledgedAt", dateTimeScalar, "When its recipient acknowledged it."),
		fielddef.Optional("acknowledgedVia", "string", "The channel kind it was acknowledged on: inapp, sms, email."),
		fielddef.Optional("digestedAt", dateTimeScalar, "When a digest carried it; null for one not batched or not yet sent."),
	}, []ir.IndexDef{
		{Keys: []string{"recipient", "reference"}, Unique: true, Name: "reference"},
		{Keys: []string{"eventId", "recipient"}, Unique: true, Name: "event"},
		{Keys: []string{"recipient", "state"}, Name: "waiting"},
	}
}

// deliveryFields are a delivery's: one per recipient, channel and attempt,
// queued, sent, delivered and read, or ending failed or acknowledged.
func deliveryFields() ([]*ir.FieldDef, []ir.IndexDef) {
	queued := ir.DeliveryQueued
	notice := "notice"
	one := "1"
	return []*ir.FieldDef{
		fielddef.Key(),
		fielddef.Optional("notice", uuidScalar, "The notice it delivers; null for a message of no notice: a reply's echo, a code."),
		fielddef.WithDefault(fielddef.Required("purpose", "string", "notice, echo, alert, code or digest."), &notice),
		fielddef.Optional("recipient", uuidScalar, "The principal it is for; null for an address no principal holds yet."),
		fielddef.Required("channelKind", "string", "The kind of channel: inapp, sms, email, chat."),
		fielddef.Optional("slot", "string", "The provider slot it was sent through (D159); null for the in-app inbox."),
		fielddef.Optional("address", "string", "The address it was sent to."),
		fielddef.WithDefault(fielddef.Required("attempt", int64Scalar, "Which attempt of its notice it is, from 1."), &one),
		fielddef.WithDefault(fielddef.Required("state", "string", "queued, sent, delivered, read, failed or acknowledged."), &queued),
		fielddef.Optional("providerMessageId", "string", "The adapter's service's id of the message, which its statuses and replies name."),
		fielddef.Optional("detail", "string", "Why it failed, or what the service said."),
		fielddef.WithDefault(fielddef.Required("queuedAt", dateTimeScalar, ""), fielddef.Now()),
		fielddef.Optional("dueAt", dateTimeScalar, "When it is to be sent: later than queuedAt in quiet hours."),
		fielddef.Optional("sentAt", dateTimeScalar, ""),
		fielddef.Optional("deliveredAt", dateTimeScalar, ""),
		fielddef.Optional("readAt", dateTimeScalar, ""),
		fielddef.Optional("failedAt", dateTimeScalar, ""),
		fielddef.Optional("acknowledgedAt", dateTimeScalar, ""),
		fielddef.Optional("endedAt", dateTimeScalar, "When it reached a state it leaves no more, which its retention counts from."),
	}, []ir.IndexDef{
		{Keys: []string{"notice"}, Name: "notice"},
		{Keys: []string{"providerMessageId"}, Name: "provider_message"},
		{Keys: []string{"endedAt"}, Name: "ended"},
	}
}

// routeFields are a route's: an event kind and a filter on the record, its
// recipients, an urgency that overrides the event's, and an escalation.
func routeFields() ([]*ir.FieldDef, []ir.IndexDef) {
	on := "true"
	return []*ir.FieldDef{
		fielddef.Key(),
		fielddef.Required("name", "string", "What the route is, for whoever edits it."),
		fielddef.Required("eventKind", "string", "The event kind it matches, or * for every kind."),
		fielddef.Optional("subjectTable", "string", "The table whose events it matches, by its type's name; null for any."),
		fielddef.Optional("filter", jsonScalar, "A filter on the record, in the repositories' filter syntax: { status: { eq: \"open\" } }; null for every record."),
		fielddef.Required("recipients", jsonScalar, "Who it reaches: a list of { path }, a relation path of the record to principals (assignees, project.owner); { principal }, a user's id; { role }, the users holding a role; or { party: { table, key } } (D157)."),
		fielddef.Optional("urgency", "string", "The urgency it sends at in place of the event's; null for the event's."),
		fielddef.Optional("escalation", jsonScalar, "What an urgent notice not acknowledged in time does: a list of steps { afterSeconds, channels?, recipients? }, each after the one before."),
		fielddef.WithDefault(fielddef.Required("enabled", "boolean", "Whether it routes."), &on),
		fielddef.WithDefault(fielddef.Required("createdAt", dateTimeScalar, ""), fielddef.Now()),
		fielddef.Optional("createdBy", uuidScalar, "Who made it."),
	}, []ir.IndexDef{
		{Keys: []string{"eventKind"}, Name: "event_kind"},
	}
}

// preferenceFields are a principal's preference for an event kind and an
// urgency: the channels in the order they fall through, quiet hours, a time
// zone and a digest schedule. A row of no principal is the default, seed
// data the app writes.
func preferenceFields() ([]*ir.FieldDef, []ir.IndexDef) {
	any := "*"
	return []*ir.FieldDef{
		fielddef.Key(),
		fielddef.Optional("principal", uuidScalar, "Whose preference it is; null for the default every principal without one of their own takes."),
		fielddef.WithDefault(fielddef.Required("eventKind", "string", "The event kind it is for, or * for every kind."), &any),
		fielddef.WithDefault(fielddef.Required("urgency", "string", "The urgency it is for, or * for every one."), &any),
		{Name: "channels", Comment: "The channel kinds a notice goes out on, in the order a failure falls through: sms, email, chat; inapp is the inbox, which every notice reaches.", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, Required: true},
		fielddef.Optional("quietStart", timeScalar, "When quiet hours start, a time of day in the time zone; null for none."),
		fielddef.Optional("quietEnd", timeScalar, "When they end."),
		fielddef.Optional("timeZone", timeZoneScalar, "The IANA time zone quiet hours and digests are read in; UTC when null."),
		fielddef.Optional("digest", ruleScalar, "The RRULE a digest goes out on (FREQ=DAILY;BYHOUR=8;BYMINUTE=0); null sends digest notices at once."),
	}, []ir.IndexDef{
		{Keys: []string{"principal"}, Name: "principal"},
	}
}

// subscriptionFields are a digest's or a brief's: a saved query, a
// recurrence rule (D152), a recipient and its channels.
func subscriptionFields() ([]*ir.FieldDef, []ir.IndexDef) {
	on := "true"
	return []*ir.FieldDef{
		fielddef.Key(),
		fielddef.Required("name", "string", "What the brief is called."),
		fielddef.Required("principal", uuidScalar, "Whom it goes to; the query runs as them."),
		fielddef.Required("subjectTable", "string", "The table it reads, by its type's name."),
		fielddef.Optional("filter", jsonScalar, "The saved query: a filter in the repositories' syntax; null for every row the principal reads."),
		fielddef.Optional("titleField", "string", "The field each row is listed by; the key when null."),
		fielddef.Required("rule", ruleScalar, "The RRULE it goes out on (D152)."),
		fielddef.Required("start", localDateTimeScalar, "The wall date-time the rule starts from: 2026-01-05T08:00:00."),
		fielddef.Required("timeZone", timeZoneScalar, "The IANA time zone the rule is read in."),
		{Name: "channels", Comment: "The channel kinds it goes out on.", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, Required: true},
		fielddef.WithDefault(fielddef.Required("enabled", "boolean", "Whether it goes out."), &on),
		fielddef.Optional("nextAt", dateTimeScalar, "When it next goes out."),
		fielddef.Optional("lastSentAt", dateTimeScalar, "When it last went out."),
		fielddef.WithDefault(fielddef.Required("createdAt", dateTimeScalar, ""), fielddef.Now()),
	}, nil
}

// trustFields are a channel kind's trust: its level, and the permissions a
// reply on it may use, of those its principal holds.
func trustFields() ([]*ir.FieldDef, []ir.IndexDef) {
	return []*ir.FieldDef{
		fielddef.Key(),
		{Name: "channelKind", Comment: "The kind of channel: sms, email, chat.", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Unique: true},
		fielddef.Required("level", "string", "low, standard or high."),
		{Name: "permissions", Comment: "The permissions a reply on the channel may use, of those its principal holds; null for all of them. Acknowledging a notice needs none.", TypeRef: ir.TypeRef{Name: "string", IsArray: true}},
	}, nil
}

// replyFields are a reply's audit: what came in, on which channel and from
// whom, what interpreted it, what it ran, and how to undo it.
func replyFields() ([]*ir.FieldDef, []ir.IndexDef) {
	return []*ir.FieldDef{
		fielddef.Key(),
		fielddef.WithDefault(fielddef.Required("receivedAt", dateTimeScalar, ""), fielddef.Now()),
		fielddef.Required("channelKind", "string", "The kind of channel it came on."),
		fielddef.Optional("slot", "string", "The provider slot that received it."),
		fielddef.Required("address", "string", "The sender's address, normalised."),
		fielddef.Optional("providerMessageId", "string", "The service's id of the message."),
		fielddef.Optional("identity", uuidScalar, "The channel identity it resolved through; null for an unknown sender."),
		fielddef.Optional("principal", uuidScalar, "The principal it ran as."),
		fielddef.Required("body", "string", "The text as it came."),
		fielddef.Required("interpreter", "string", "What read the text: keyword, the core's own reader, or the name of what the app plugged in."),
		fielddef.Optional("verb", "string", "What the text asked: ack, done, undo, a code."),
		fielddef.Optional("notice", uuidScalar, "The notice it answered."),
		fielddef.Optional("reference", int64Scalar, "The reference it named."),
		fielddef.Required("outcome", "string", "done, refused, unknown, ambiguous or failed."),
		fielddef.Optional("detail", "string", "Why, for an outcome that is not done."),
		fielddef.Optional("undo", jsonScalar, "What undoing it needs; null for what cannot be undone."),
		fielddef.Optional("undoneAt", dateTimeScalar, "When it was undone."),
	}, []ir.IndexDef{
		{Keys: []string{"principal", "receivedAt"}, Name: "principal"},
	}
}

// dispatchFields are a message of the notifier's queue: a step and what it
// is of, each due when its message is (D80). A raise step is an @event's
// raise trigger's (#824): its event is the event's id, the table, the row's
// key and the kind.
func dispatchFields() []*ir.FieldDef {
	return []*ir.FieldDef{
		fielddef.Required("step", "string", "route, raise, deliver, timeout, escalate, digest or brief."),
		fielddef.Optional("event", jsonScalar, "The event a route step routes, or the id, table, key and kind of the one a raise step raises."),
		fielddef.Optional("notice", uuidScalar, "The notice an escalate step is of."),
		fielddef.Optional("delivery", uuidScalar, "The delivery a deliver or timeout step is of."),
		fielddef.Optional("recipient", uuidScalar, "The principal a digest step is for."),
		fielddef.Optional("subscription", uuidScalar, "The subscription a brief step sends."),
	}
}

func sortedTypes(schema *ir.Schema) []string {
	names := make([]string, 0, len(schema.Types))
	for name := range schema.Types {
		names = append(names, name)
	}
	for i := 1; i < len(names); i++ {
		for j := i; j > 0 && names[j] < names[j-1]; j-- {
			names[j], names[j-1] = names[j-1], names[j]
		}
	}
	return names
}
