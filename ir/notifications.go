package ir

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
)

// Events, notifications and channels (D153).
//
// A DB table declares the events its rows raise with @event: a kind, the
// fields of the row its payload carries, the field a notice is titled by,
// and a default urgency. An operation, a handler or a behavior raises one
// in the transaction of the change that caused it. The notifier, a
// runtime of the core, routes each event to its recipients by the rows of
// a route table, holds each recipient to the record's audience at send
// time, and delivers it per recipient through the channel adapters an
// environment configures (D159), over the rows of a preference table.
//
// The notifier's tables are classes the app declares and the loader
// fills, one class per part, each marked @notifier("<part>"): the inbox
// (one notice per recipient and event, the in-app inbox), the deliveries
// (one row per recipient, channel and attempt), the routes, the
// preferences, the subscriptions (digests and briefs), the trust of each
// channel kind, the replies (the audit of every message a principal sent
// back), and the dispatch queue, a D80 queue the notifier's worker drains.
//
// A class marked @channelIdentities is the table of channel identities:
// an address on a channel (an email address, a phone number, a messaging
// handle) and the principal it resolves to, verified by a code sent to it
// and replied with or entered by hand at a lower trust. A reply on a
// verified identity runs as its principal (ground rule 5); section 7
// (D157) resolves an identity to a party row through the same columns.

// EventDef is one @event of a DB table (D153).
//
// In TypeScript: @event<T>({ kind, payload?, title?, urgency?, description?, raise? })
type EventDef struct {
	// Kind names the event: dotted lower-camel words, ticket.assigned. A
	// kind a behavior of the table emits (D104) is its use's member, a
	// dot and the behavior's kind (recurrence.missed), which an @event
	// may declare to set its urgency and title.
	Kind string `json:"kind" yaml:"kind"`

	// Payload are the fields of the row the event's payload carries, as
	// the row holds them when the event is raised. Empty carries none.
	Payload []string `json:"payload,omitempty" yaml:"payload,omitempty"`

	// Title is the field of the row a notice of the event is titled by;
	// empty titles it by the kind and the row's key.
	Title string `json:"title,omitempty" yaml:"title,omitempty"`

	// Urgency is the event's default urgency, one of Urgencies; empty is
	// UrgencyNormal. A route may override it.
	Urgency string `json:"urgency,omitempty" yaml:"urgency,omitempty"`

	// Description says what the event means, for a reader of the routes.
	Description string `json:"description,omitempty" yaml:"description,omitempty"`

	// Raise is the change of the row that raises the event (#824); nil
	// for an event only code raises.
	Raise *EventRaise `json:"raise,omitempty" yaml:"raise,omitempty"`
}

// EventRaise is an @event's raise (#824): the writes to a row of its table
// that raise the event, whatever wrote the row. Its options mean what an
// @enqueueOnChange's do. sqlgen writes a trigger on the table that puts a
// raise step (a new event id, the table, the row's key and the kind) on the
// notifier's dispatch queue in the writer's transaction, and the notifier's
// worker reads the payload fields from the row and routes the event, as a
// call of raise does: a step that runs again routes the same event.
type EventRaise struct {
	// On are the writes that raise, in the order EventRaiseWrites lists
	// them: insert and update. A delete leaves the worker no row to read.
	On []string `json:"on" yaml:"on"`

	// Fields are the fields of the table whose change makes an update
	// raise: an update that changes none of them, as IS DISTINCT FROM
	// compares them, raises nothing. Empty raises on every update. A
	// relation is its key's column.
	Fields []string `json:"fields,omitempty" yaml:"fields,omitempty"`

	// When are the conditions the row as written must meet to raise, all
	// of them, in order.
	When []*EnqueueCondition `json:"when,omitempty" yaml:"when,omitempty"`
}

// EventRaiseWrites are the writes an @event's raise takes, in the order
// its On lists them.
func EventRaiseWrites() []string {
	return []string{EnqueueOnInsert, EnqueueOnUpdate}
}

// NotifierStepRaise is the dispatch queue's step a raise trigger puts on
// it (#824): its event holds the event's id, the table, the row's key and
// the kind.
const NotifierStepRaise = "raise"

// The urgency of an event (D153).
const (
	// UrgencyUrgent is sent now, ignores quiet hours, and needs an
	// acknowledgement: unacknowledged, it follows its route's escalation.
	UrgencyUrgent = "urgent"
	// UrgencyNormal is sent now, or at the end of the recipient's quiet
	// hours.
	UrgencyNormal = "normal"
	// UrgencyDigest is batched into the recipient's next digest.
	UrgencyDigest = "digest"
	// UrgencyRecord is history alone: a notice in the inbox, nothing sent.
	UrgencyRecord = "record"
)

// Urgencies are the urgencies of an event, from the most pressing.
var Urgencies = []string{UrgencyUrgent, UrgencyNormal, UrgencyDigest, UrgencyRecord}

// EventKindPattern is the form of an event's kind: dotted lower-camel
// words, at least two (ticket.assigned).
var EventKindPattern = regexp.MustCompile(`^[a-z][A-Za-z0-9]*(\.[a-z][A-Za-z0-9]*)+$`)

// OriginNotifications marks a field or a type the loader added for the
// notifier (D153): a @notifier class's fields and a @channelIdentities
// class's.
const OriginNotifications = "notifications"

// NotifierDef marks a DB class that is one of the notifier's tables
// (D153), its part one of NotifierParts. The loader fills its fields.
type NotifierDef struct {
	Part string `json:"part" yaml:"part"`
}

// The parts of the notifier, each a class the app declares with
// @notifier("<part>").
const (
	// NotifierInbox is the in-app inbox: one notice per recipient and
	// event, numbered per recipient, which a reply names.
	NotifierInbox = "inbox"
	// NotifierDeliveries is one row per recipient, channel and attempt.
	NotifierDeliveries = "deliveries"
	// NotifierRoutes is the routes: which events reach whom, how urgent,
	// and how an unacknowledged one escalates.
	NotifierRoutes = "routes"
	// NotifierPreferences is each principal's channels, quiet hours, time
	// zone and digest schedule by event kind and urgency.
	NotifierPreferences = "preferences"
	// NotifierSubscriptions is the digests and briefs: a saved query, a
	// recurrence rule, a recipient and its channels.
	NotifierSubscriptions = "subscriptions"
	// NotifierChannelTrust is the trust level of each channel kind and the
	// permissions a reply on it may use.
	NotifierChannelTrust = "channelTrust"
	// NotifierReplies is the audit of each message a principal sent back:
	// its channel, what interpreted it, what it ran, and its undo.
	NotifierReplies = "replies"
	// NotifierDispatch is the D80 queue the notifier's worker drains: an
	// event to route, a delivery to send, a timeout, an escalation, a
	// digest or a subscription's brief, each due when its message is.
	NotifierDispatch = "dispatch"
	// NotifierPushDevices is the mobile and browser push devices a wake
	// channel (deliveryMode "wake", #932) signals: one row per device a
	// principal registered, its push token sealed at rest when the
	// database encrypts fields (D85), revoked on sign-out or when its push
	// service reports the token dead.
	NotifierPushDevices = "pushDevices"
)

// NotifierParts are the parts of the notifier, in order.
var NotifierParts = []string{NotifierInbox, NotifierDeliveries, NotifierRoutes, NotifierPreferences, NotifierSubscriptions, NotifierChannelTrust, NotifierReplies, NotifierDispatch, NotifierPushDevices}

// NotifierRequiredParts are the parts a schema that uses the notifier
// declares: what routing and sending an event write.
var NotifierRequiredParts = []string{NotifierInbox, NotifierDeliveries, NotifierRoutes, NotifierDispatch}

// ChannelIdentitiesDef marks the DB class that is the table of channel
// identities (D153). The loader fills its fields. A schema has at most
// one.
type ChannelIdentitiesDef struct{}

// The fields of a @channelIdentities table, which the loader adds.
const (
	// ChannelIdentityKindField is the kind of address: one of
	// AddressKinds.
	ChannelIdentityKindField = "kind"
	// ChannelIdentityAddressField is the address, normalised: an email
	// address in lower case, a phone number as + and its digits, a handle
	// as its adapter writes it.
	ChannelIdentityAddressField = "address"
	// ChannelIdentityPrincipalKindField is the kind of principal the
	// address resolves to: PrincipalUser, or PrincipalParty once D157
	// adds parties.
	ChannelIdentityPrincipalKindField = "principalKind"
	// ChannelIdentityPrincipalTableField is the table of a party the
	// address resolves to, by its type's name; null for a user.
	ChannelIdentityPrincipalTableField = "principalTable"
	// ChannelIdentityPrincipalField is the principal's id: the user's, or
	// the party row's key.
	ChannelIdentityPrincipalField = "principal"
	// ChannelIdentityTrustField is how the address was confirmed: one of
	// IdentityTrusts.
	ChannelIdentityTrustField = "trust"
	// ChannelIdentityVerifiedAtField is when it was verified or entered.
	ChannelIdentityVerifiedAtField = "verifiedAt"
	// ChannelIdentityCodeHashField, ChannelIdentityCodePurposeField,
	// ChannelIdentityCodeExpiresAtField and ChannelIdentityCodeAttemptsField
	// hold a code sent to the address and not yet replied with: its
	// SHA-256, what it is for (verify, reset), when it expires and how
	// many wrong answers it has had.
	ChannelIdentityCodeHashField      = "codeHash"
	ChannelIdentityCodePurposeField   = "codePurpose"
	ChannelIdentityCodeExpiresAtField = "codeExpiresAt"
	ChannelIdentityCodeAttemptsField  = "codeAttempts"
	// ChannelIdentityCreatedAtField and ChannelIdentityRevokedAtField are
	// when the identity was added and when it stopped resolving.
	ChannelIdentityCreatedAtField = "createdAt"
	ChannelIdentityRevokedAtField = "revokedAt"
	// ChannelIdentityLoginOwnedField marks a row that tracks the user's
	// login email (#815); changing the login revokes it without affecting
	// addresses added separately.
	ChannelIdentityLoginOwnedField = "loginOwned"
)

// The fields of a @notifier("pushDevices") table, which the loader adds
// (#932). The device's token is the only value a wake adapter's
// deviceHandle carries; no field of a notice ever reaches a push service.
const (
	// PushDevicePrincipalField is the user the device wakes for.
	PushDevicePrincipalField = "principal"
	// PushDevicePlatformField is the push service: one of PushPlatforms.
	PushDevicePlatformField = "platform"
	// PushDeviceTokenField is the device's push token, or the opaque
	// handle a blind push gateway issued for it: Encrypted<string> when
	// the database's outputs.sql.encryption is set (D85).
	PushDeviceTokenField = "deviceToken"
	// PushDeviceTokenHashField is the token's SHA-256 in hex, which finds
	// a token registered again without opening a ciphertext.
	PushDeviceTokenHashField = "deviceTokenHash"
	// PushDeviceWakeCapabilityHashField is the SHA-256 in hex of the
	// opaque wake capability the registration answered once, which a
	// later registration presents to rotate the device's token in place.
	PushDeviceWakeCapabilityHashField = "wakeCapabilityHash"
	// PushDeviceKeyAttestationField is what the client attested of its
	// device key (App Attest, Android key attestation), as it sent it.
	PushDeviceKeyAttestationField = "keyAttestation"
	// PushDeviceSessionField is the session the device registered under:
	// signing that session out revokes the device.
	PushDeviceSessionField = "session"
	// PushDeviceLastSeenAtField is when the client last registered the
	// device; the oldest is evicted past the per-principal cap.
	PushDeviceLastSeenAtField = "lastSeenAt"
	// PushDeviceFailedDeliveriesField counts consecutive wakes that
	// failed; PushDeviceFailureCap of them revoke the device.
	PushDeviceFailedDeliveriesField = "failedDeliveries"
	// PushDeviceRevokedAtField and PushDeviceRevokedReasonField are when
	// the device stopped taking wakes and why: one of the
	// PushDeviceRevoked reasons.
	PushDeviceRevokedAtField     = "revokedAt"
	PushDeviceRevokedReasonField = "revokedReason"
	// PushDeviceCreatedAtField is when the device was registered.
	PushDeviceCreatedAtField = "createdAt"
)

// The push services a device registers with (#932).
const (
	PushPlatformAPNs    = "apns"
	PushPlatformFCM     = "fcm"
	PushPlatformWebPush = "webpush"
)

// PushPlatforms are the push services, in order.
var PushPlatforms = []string{PushPlatformAPNs, PushPlatformFCM, PushPlatformWebPush}

// Why a push device was revoked (#932).
const (
	PushDeviceRevokedSignOut      = "signout"
	PushDeviceRevokedTokenInvalid = "tokenInvalid"
	PushDeviceRevokedFailures     = "failures"
	PushDeviceRevokedEvicted      = "evicted"
	PushDeviceRevokedReassigned   = "reassigned"
	PushDeviceRevokedUser         = "user"
)

// PushDeviceCap is how many active devices a principal holds by default;
// a registration past it evicts the device seen longest ago, so one
// notice fans out to a bounded number of wakes (#932).
const PushDeviceCap = 20

// PushDeviceFailureCap is how many consecutive failed wakes revoke a
// device (#932).
const PushDeviceFailureCap = 5

// The delivery modes of a channel adapter (D159, #932): a content channel
// carries the notice's words; a wake channel carries an opaque signal
// alone, and the woken client reads the notice over authenticated HTTP.
const (
	DeliveryModeContent = "content"
	DeliveryModeWake    = "wake"
)

// The kinds of address a channel identity holds.
const (
	AddressEmail  = "email"
	AddressPhone  = "phone"
	AddressHandle = "handle"
)

// EmailScalar is the scalar of an email address. A User table whose login
// is one has its login written as an email channel identity (#815).
const EmailScalar = "Contact.Email"

// IsEmailScalar reports whether the scalar named name holds an email
// address.
func IsEmailScalar(name string) bool { return name == EmailScalar }

// AddressKinds are the kinds of address, in order.
var AddressKinds = []string{AddressEmail, AddressPhone, AddressHandle}

// How a channel identity was confirmed.
const (
	// IdentityUnverified is an address added and not yet confirmed: it
	// resolves to no one.
	IdentityUnverified = "unverified"
	// IdentityVerified is an address that replied with the code sent to
	// it.
	IdentityVerified = "verified"
	// IdentityEntered is an address entered by hand by someone with the
	// permission to: it resolves, and a reply on it runs at the lowest
	// trust.
	IdentityEntered = "entered"
)

// IdentityTrusts are how a channel identity may be confirmed, in order.
var IdentityTrusts = []string{IdentityUnverified, IdentityVerified, IdentityEntered}

// The levels of trust a channel kind may have (the channelTrust table's
// level). A level is a label; what a reply may run is the row's
// permissions.
const (
	TrustLow      = "low"
	TrustStandard = "standard"
	TrustHigh     = "high"
)

// TrustLevels are the levels, from the least.
var TrustLevels = []string{TrustLow, TrustStandard, TrustHigh}

// The states of a notice in the inbox.
const (
	NoticeUnread       = "unread"
	NoticeRead         = "read"
	NoticeAcknowledged = "acknowledged"
	NoticeDone         = "done"
)

// The states of a delivery: queued, then sent, delivered and read, or it
// ends failed or acknowledged.
const (
	DeliveryQueued       = "queued"
	DeliverySent         = "sent"
	DeliveryDelivered    = "delivered"
	DeliveryRead         = "read"
	DeliveryFailed       = "failed"
	DeliveryAcknowledged = "acknowledged"
)

// DeliveryStates are the states of a delivery, in order.
var DeliveryStates = []string{DeliveryQueued, DeliverySent, DeliveryDelivered, DeliveryRead, DeliveryFailed, DeliveryAcknowledged}

// EventTables returns the schema's tables that declare an @event, in name
// order.
func (s *Schema) EventTables() []*TypeDef {
	var out []*TypeDef
	for _, name := range s.typeNames() {
		if td := s.Types[name]; td != nil && len(td.Events) > 0 {
			out = append(out, td)
		}
	}
	return out
}

// NotifierTable returns the schema's class marked @notifier(part), or nil.
func (s *Schema) NotifierTable(part string) *TypeDef {
	for _, name := range s.typeNames() {
		if td := s.Types[name]; td != nil && td.Notifier != nil && td.Notifier.Part == part {
			return td
		}
	}
	return nil
}

// ChannelIdentitiesTable returns the schema's @channelIdentities class, or
// nil.
func (s *Schema) ChannelIdentitiesTable() *TypeDef {
	for _, name := range s.typeNames() {
		if td := s.Types[name]; td != nil && td.ChannelIdentities != nil {
			return td
		}
	}
	return nil
}

// UsesNotifications reports whether the DB schema uses the notifier: it
// declares an @event, a @notifier class or a @channelIdentities class. An
// API over such a database needs a channel adapter (D159's coverage).
func (s *Schema) UsesNotifications() bool {
	if s == nil {
		return false
	}
	for _, td := range s.Types {
		if td != nil && (len(td.Events) > 0 || td.Notifier != nil || td.ChannelIdentities != nil) {
			return true
		}
	}
	return false
}

// EventOf returns td's @event of kind, or nil.
func (td *TypeDef) EventOf(kind string) *EventDef {
	for _, event := range td.Events {
		if event != nil && event.Kind == kind {
			return event
		}
	}
	return nil
}

// validateEvents checks what td's @event declarations alone decide: each
// kind's form, each urgency a known one, no kind twice. What needs the
// fields (that payload and title name fields of the table) is the loader's
// verification pass's.
func validateEvents(td *TypeDef) []error {
	var errs []error
	seen := map[string]bool{}
	for _, event := range td.Events {
		if event == nil {
			continue
		}
		if !EventKindPattern.MatchString(event.Kind) {
			errs = append(errs, fmt.Errorf("%s: @event kind %q is dotted lower-camel words, at least two, as ticket.assigned", td.Name, event.Kind))
		}
		if seen[event.Kind] {
			errs = append(errs, fmt.Errorf("%s: @event kind %q is declared twice", td.Name, event.Kind))
		}
		seen[event.Kind] = true
		if event.Urgency != "" && !slices.Contains(Urgencies, event.Urgency) {
			errs = append(errs, fmt.Errorf("%s: @event %s: urgency %q is none of %v", td.Name, event.Kind, event.Urgency, Urgencies))
		}
		if event.Raise != nil {
			if err := CheckEventRaise(event.Raise); err != nil {
				errs = append(errs, fmt.Errorf("%s: @event %s: raise %w", td.Name, event.Kind, err))
			}
		}
	}
	if td.Notifier != nil && !slices.Contains(NotifierParts, td.Notifier.Part) {
		errs = append(errs, fmt.Errorf("%s: @notifier part %q is none of %v", td.Name, td.Notifier.Part, NotifierParts))
	}
	if len(td.Events) > 0 && (td.Notifier != nil || td.ChannelIdentities != nil) {
		errs = append(errs, fmt.Errorf("%s: @event marks a table of the application's rows, and %s is the notifier's own", td.Name, td.Name))
	}
	if td.Notifier != nil && td.ChannelIdentities != nil {
		errs = append(errs, fmt.Errorf("%s: a class is one of the notifier's tables or the channel identities, not both", td.Name))
	}
	return errs
}

// CheckEventRaise checks what an @event's raise alone decides (#824): its
// writes are insert and update, each once; fields only with an update,
// each named once; and each condition on a field and one of isNull,
// notNull and equals. Whether the fields and conditions name columns of
// the table is the loader's verification pass's.
func CheckEventRaise(raise *EventRaise) error {
	if len(raise.On) == 0 {
		return fmt.Errorf(`on names no write; list the writes that raise the event, as on: ["insert", "update"]`)
	}
	seen := map[string]bool{}
	for _, write := range raise.On {
		switch {
		case write == EnqueueOnDelete:
			return fmt.Errorf(`on names "delete", which leaves the notifier no row to read the event from; raise it in code before the delete`)
		case !slices.Contains(EventRaiseWrites(), write):
			return fmt.Errorf("on names %q; it lists insert and update", write)
		case seen[write]:
			return fmt.Errorf("on names %q twice", write)
		}
		seen[write] = true
	}
	if len(raise.Fields) > 0 && !seen[EnqueueOnUpdate] {
		return fmt.Errorf("fields names the fields whose change makes an update raise the event, and on names no update")
	}
	fields := map[string]bool{}
	for _, f := range raise.Fields {
		if f == "" || fields[f] {
			return fmt.Errorf("fields names %q twice or empty", f)
		}
		fields[f] = true
	}
	for i, c := range raise.When {
		if c == nil || c.Field == "" {
			return fmt.Errorf("when[%d] names no field", i)
		}
		set := 0
		for _, on := range []bool{c.IsNull, c.NotNull, c.Equals != nil} {
			if on {
				set++
			}
		}
		if set != 1 {
			return fmt.Errorf("when[%d] on %s sets %d of isNull, notNull and equals; a condition sets one", i, c.Field, set)
		}
		switch c.Equals.(type) {
		case nil, string, float64, bool:
		default:
			return fmt.Errorf("when[%d] equals %v; it compares with a string, a number or a boolean", i, c.Equals)
		}
	}
	return nil
}

// NotifierPartsOf returns the parts the schema declares, sorted.
func (s *Schema) NotifierPartsOf() []string {
	var parts []string
	for _, td := range s.Types {
		if td != nil && td.Notifier != nil {
			parts = append(parts, td.Notifier.Part)
		}
	}
	sort.Strings(parts)
	return parts
}
