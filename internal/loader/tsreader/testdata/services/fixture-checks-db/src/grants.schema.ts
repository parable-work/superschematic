import { Contact, Generic, Identity, Temporal } from "superscalar";
import { Default, Nullable, Secret, Validate, check, jsonField } from "@superschematic/schema";
import { AutoGenerate, Relation, key } from "@superschematic/db";

// Whose access a grant is.
export enum GrantScope {
  Personal = "personal",
  Workspace = "workspace"
}

// Someone who asks for access or approves it.
export abstract class Member {
  @key
  id: AutoGenerate<Identity.UUID>;
  email: Contact.Email;
}

// What a request holds beside its fields: a value of its own, with a check
// of its own.
@check<GrantNote>({
  name: "said_or_linked",
  require: { hasValue: { exactlyOne: ["text", "link"] } },
  message: "Write a note or link one."
})
@jsonField
export abstract class GrantNote {
  text?: string;
  link?: string;
}

// Everything that has a beginning and an end.
@check<Period>({
  name: "window",
  when: { startsAt: { isNull: false }, endsAt: { isNull: false } },
  require: { endsAt: { gt: { field: "startsAt" } } },
  message: "It has to end after it starts."
})
@jsonField
export abstract class Period {
  startsAt: Nullable<Temporal.DateTime>;
  endsAt: Nullable<Temporal.DateTime>;
}

// Access someone asked for. Its checks read one kind of field each.
@check<Grant>({
  name: "second_person",
  require: { approverId: { ne: { field: "requester" } } },
  message: "Nobody approves their own access."
})
@check<Grant>({
  name: "personal",
  when: { scope: GrantScope.Personal },
  require: { member: { isNull: false } },
  message: "Choose whose access it is."
})
@check<Grant>({
  name: "shared",
  when: { scope: { ne: GrantScope.Personal } },
  require: { member: { isNull: true } },
  message: "Access for the Workspace belongs to no single person."
})
@check<Grant>({
  name: "closing",
  require: { hasValue: { allOrNone: ["closedAt", "closeReason", "closedByEmail"] } },
  message: "Say why, when and who when you close it."
})
@check<Grant>({
  name: "days",
  when: { validFrom: { isNull: false }, validTill: { isNull: false } },
  require: { validTill: { gte: { field: "validFrom" } } },
  message: "The last day is not before the first."
})
@check<Grant>({
  name: "within_budget",
  when: { spent: { isNull: false }, budget: { isNull: false } },
  require: { spent: { lte: { field: "budget" } } },
  message: "It has spent more than its budget."
})
@check<Grant>({
  name: "seat_count",
  require: { anyOf: [{ seats: { isNull: true } }, { seats: { between: [1, 500], notIn: [13] } }] },
  message: "From 1 to 500 seats, and not 13."
})
@check<Grant>({
  name: "proof",
  when: { createdFor: { gte: "2026-01-01T00:00:00Z" } },
  require: { hasValue: { exactlyOne: ["token", "extra", "tags"] } },
  message: "Choose one: a token, more to say, or tags."
})
export abstract class Grant extends Period {
  // It begins with the time, so new grants lie side by side in the index.
  @key
  id: AutoGenerate<Identity.UUID, { version: 7 }>;
  scope: Default<GrantScope, GrantScope.Personal>;
  requester: Relation<Member>;
  approver: Nullable<Relation<Member>>;
  member: Nullable<Relation<Member, { onDelete: "SET NULL" }>>;
  closedAt: Nullable<Temporal.DateTime>;
  closeReason: Nullable<Validate<string, { maxLength: 200 }>>;
  closedByEmail: Nullable<Contact.Email>;
  validFrom: Nullable<Temporal.Date>;
  validTill: Nullable<Temporal.Date>;
  spent: Nullable<Generic.Int64>;
  budget: Nullable<Generic.Int64>;
  seats: Nullable<Generic.Int64>;
  createdFor: Temporal.DateTime;
  token: Nullable<Secret<string>>;
  extra: Nullable<Generic.JSON>;
  tags: Nullable<string[]>;
  note: Nullable<GrantNote>;
}
