// Type-level checks of @check. Nothing imports this file: `bun run
// typecheck`, which `make ts` runs, checks it, and fails on an expected
// error (@ts-expect-error) that no longer errors.
import { check } from "./check";
import type { CheckCondition, CheckField, CheckValue } from "./check";
import type { Default, Nullable, Secret, Validate } from "./wrappers";

type Brand<T, N extends string> = T & { readonly __brand: N };
type UUID = Brand<string, "Identity.UUID">;
type DateTime = Brand<string, "Temporal.DateTime">;
type Int64 = Brand<number, "Generic.Int64">;
// @superschematic/db's Relation and ForeignKey, known by their markers.
type Relation<T> = T & { readonly __relation: true };
type ForeignKey<T> = T & { readonly __foreignKey: true };

enum Scope {
  Personal = "personal",
  Team = "team",
}

abstract class Member {
  id: UUID;
}

abstract class Grant {
  id: UUID;
  scope: Default<Scope, Scope.Personal>;
  approver: Nullable<Relation<Member>>;
  requester: Relation<Member>;
  startsAt: Nullable<DateTime>;
  endsAt?: DateTime;
  seats: Nullable<Validate<Int64, { min: 1 }>>;
  open: boolean;
  tags: Nullable<string[]>;
  note: Nullable<string>;
  place: Nullable<ForeignKey<string>>;
  hidden: Nullable<Secret<Default<Scope, Scope.Personal>>>;
}

// A field is read by its name, a relation by its key's too.
const relation: CheckField<Grant> = "approver";
const key: CheckField<Grant> = "approverId";
// @ts-expect-error no field of the class
const unknown: CheckField<Grant> = "approvers";
// @ts-expect-error a field that is no relation has no key
const noKey: CheckField<Grant> = "noteId";

// A value is a member of the field's enum, a text, a number or a boolean.
const member: CheckValue<Grant["scope"]> = Scope.Team;
const moment: CheckValue<Grant["startsAt"]> = "2026-12-25T09:00:00Z";
const count: CheckValue<Grant["seats"]> = 3;
const hidden: CheckValue<Grant["hidden"]> = Scope.Personal;
const place: CheckValue<Grant["place"]> = "west";
// @ts-expect-error a member's text is not the member
const text: CheckValue<Grant["scope"]> = "personal";
// @ts-expect-error a list has no one value
const list: CheckValue<Grant["tags"]> = ["a"];

const window: CheckCondition<Grant> = {
  startsAt: { isNull: false },
  endsAt: { isNull: false, gt: { field: "startsAt" } },
};

@check<Grant>({ name: "second_person", require: { approver: { ne: { field: "requester" } } }, message: "Nobody approves their own access." })
@check<Grant>({ name: "by_key", require: { approverId: { ne: { field: "requesterId" } } }, message: "Nobody approves their own access." })
@check<Grant>({ name: "personal", when: { scope: Scope.Personal }, require: { note: { isNull: false } }, message: "Say whose it is." })
@check<Grant>({ name: "window", when: { startsAt: { isNull: false }, endsAt: { isNull: false } }, require: window, message: "It has to end after it starts." })
@check<Grant>({ name: "seats", require: { anyOf: [{ seats: { isNull: true } }, { open: true, seats: { between: [1, 500], notIn: [13] } }] }, message: "From 1 to 500." })
@check<Grant>({ name: "groups", require: { hasValue: { exactlyOne: ["note", "tags"], allOrNone: ["startsAt", "endsAt", "approver"] } }, message: "One of them." })
export abstract class Declared extends Grant {}

export function refused(): void {
  // @ts-expect-error a check has a message
  check<Grant>({ name: "a", require: { note: { isNull: false } } });
  // @ts-expect-error and a condition to hold
  check<Grant>({ name: "a", message: "A." });
  // @ts-expect-error a field the class does not declare
  check<Grant>({ name: "a", require: { reason: { isNull: false } }, message: "A." });
  check<Grant>({
    name: "a",
    // @ts-expect-error a member of another enum
    require: { scope: "team" },
    message: "A.",
  });
  check<Grant>({
    name: "a",
    // @ts-expect-error a text where the field holds a number
    require: { seats: { gte: "1" } },
    message: "A.",
  });
  check<Grant>({
    name: "a",
    // @ts-expect-error a list has two fields or more
    require: { hasValue: { exactlyOne: ["note"] } },
    message: "A.",
  });
  check<Grant>({
    name: "a",
    // @ts-expect-error no such word
    require: { hasValue: { atMostOne: ["note", "tags"] } },
    message: "A.",
  });
  check<Grant>({
    name: "a",
    // @ts-expect-error no such test
    require: { note: { like: "a%" } },
    message: "A.",
  });
}

void [relation, key, unknown, noKey, member, moment, count, hidden, place, text, list];
