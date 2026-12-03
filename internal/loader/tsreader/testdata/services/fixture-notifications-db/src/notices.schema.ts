import { Contact, Identity, Temporal } from "superscalar";
import { Nullable } from "@superschematic/schema";
import {
  AutoGenerate,
  Relation,
  Seats,
  User,
  UserRole,
  audience,
  channelIdentities,
  event,
  key,
  notifier,
  queue,
  references,
  seedRows,
  unique
} from "@superschematic/db";

// A person who signs in.
export abstract class Account implements User<{ login: "email" }> {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  email: Contact.Email;
}

// A named set of permissions.
export abstract class Role implements UserRole {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  name: Identity.Slug;

  permissions: string[];
}

// One message per reference a target's delete cleared, which the build
// fills (D154); the notifier raises reference.cleared on the holder.
@queue()
export abstract class ReferenceCleared {}

// A ticket, which its owner may keep to themselves. Its watchers hear of
// it; an overdue one is urgent.
@audience<Ticket>({ owner: "owner" })
@references<Ticket>({ cleared: ReferenceCleared })
@event<Ticket>({ kind: "ticket.assigned", payload: ["title", "status"], title: "title" })
@event<Ticket>({ kind: "ticket.overdue", payload: ["title"], title: "title", urgency: "urgent", description: "A ticket passed its due time open." })
@event<Ticket>({ kind: "ticket.summary", title: "title", urgency: "digest" })
@event<Ticket>({ kind: "reference.cleared", title: "title", urgency: "record" })
export abstract class Ticket {
  @key
  id: AutoGenerate<Identity.UUID>;

  title: string;

  status: string;

  owner: Identity.UUID;

  assignee: Nullable<Relation<Account, { onDelete: "SET NULL" }>>;

  watchers: Nullable<Identity.UUID[]>;

  dueAt: Nullable<Temporal.DateTime>;
}

// An issue whose watchers take a seat to hear of it, and whose lead sits in
// a seat through its field (#825); its owner may keep it to a few. Naming
// a lead raises issue.led, and a move of its status issue.moved, whatever
// writes the row (#824).
@audience<Issue>({ owner: "owner" })
@event<Issue>({ kind: "issue.statusChanged", payload: ["title", "status"], title: "title" })
@event<Issue>({
  kind: "issue.led",
  payload: ["title", "status"],
  title: "title",
  raise: { on: ["insert", "update"], fields: ["lead"], when: [{ field: "lead", notNull: true }] }
})
@event<Issue>({ kind: "issue.moved", payload: ["status"], title: "title", urgency: "record", raise: { on: ["update"], fields: ["status"] } })
export abstract class Issue implements Seats<Issue, { seats: { watcher: { max: 200 }; lead: { fromField: "lead" } } }> {
  @key
  id: AutoGenerate<Identity.UUID>;

  title: string;

  status: string;

  owner: Identity.UUID;

  lead: Nullable<Identity.UUID>;
}

// An approval someone asked for, in the shape of D158's approvals: whoever
// holds its permission hears of it and decides it by a reply (D153's
// approve and deny).
@event<Approval>({ kind: "approval.requested", title: "summary", urgency: "urgent" })
export abstract class Approval {
  @key
  id: AutoGenerate<Identity.UUID>;

  operation: string;

  summary: string;

  permission: string;

  state: string;

  decidedBy: Nullable<string>;

  decidedVia: Nullable<string>;

  decidedAt: Nullable<Temporal.DateTime>;
}

// The notifier's tables, which the build fills (D153).
@notifier("inbox")
export abstract class Notice {}

@notifier("deliveries")
export abstract class Delivery {}

// Assigned tickets reach their assignee through the to-one relation
// (#808), and an issue's status those seated as its watchers and its lead
// (#825).
@seedRows<NoticeRoute>(
  [
    { name: "Assigned tickets reach their assignee", eventKind: "ticket.assigned", subjectTable: "Ticket", recipients: [{ path: "assignee" }] },
    { name: "Status of what you watch", eventKind: "issue.statusChanged", subjectTable: "Issue", recipients: [{ seat: "watcher" }, { seat: "lead" }] }
  ],
  { key: ["name"] }
)
@notifier("routes")
export abstract class NoticeRoute {}

// Everyone hears by SMS, then email, unless their own row says otherwise:
// a row of no principal, seed data (#625), identified by whom and what it
// is for, since no unique constraint holds the rows.
@seedRows<NoticePreference>(
  [{ principal: null, eventKind: "*", urgency: "*", channels: ["sms", "email"] }],
  { key: ["principal", "eventKind", "urgency"] }
)
@notifier("preferences")
export abstract class NoticePreference {}

@notifier("subscriptions")
export abstract class Subscription {}

// A text may only acknowledge, since its sender id can be spoofed; an
// email may run what its sender may. Keyed by the unique channel kind.
@seedRows<ChannelTrust>([
  { channelKind: "sms", level: "low", permissions: [] },
  { channelKind: "email", level: "standard", permissions: null },
])
@notifier("channelTrust")
export abstract class ChannelTrust {}

@notifier("replies")
export abstract class Reply {}

@queue()
@notifier("dispatch")
export abstract class NoticeWork {}

// The addresses a principal is reached at, and that its replies come from.
@channelIdentities()
export abstract class ChannelIdentity {}
