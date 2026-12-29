import type { Bare } from "./wrappers";

// A to-one relation of @superschematic/db, known by its marker.
type ToOne = { readonly __relation: true };

type RelationNames<T> = {
  [K in Extract<keyof T, string>]-?: Bare<T[K]> extends ToOne ? K : never;
}[Extract<keyof T, string>];

/**
 * A field of `T` a check reads, by its name. A to-one relation is read by
 * its own name or by the field that holds its key: `approver` or
 * `approverId`.
 */
export type CheckField<T> = 0 extends 1 & T ? string : Extract<keyof T, string> | `${RelationNames<T>}Id`;

type CheckFieldType<T, N> = N extends keyof T ? T[N] : string;

// A mark of what a text is, and not of its values: a scalar's brand, and that
// of a plain ID which a foreign key holds (ForeignKey of @superschematic/db).
type Marked = { readonly __brand: string } | { readonly __foreignKey: true };

// Whether a text type is an enum's members: any text is none, and nor is one
// with a mark.
type IsMembers<B> = string extends B ? false : [B] extends [Marked] ? false : true;

/**
 * What a check may compare a field of type `F` with: a member of its enum,
 * a text, a number or a boolean. A time is written as text with its offset
 * (`"2026-12-25T09:00:00Z"`), a day as `"2026-12-25"`, a decimal as the text
 * that keeps its digits, and a relation as the id it holds. A list, a map
 * and an object have no such value.
 */
export type CheckValue<F> = Bare<F> extends infer B
  ? [B] extends [ToOne]
    ? string
    : [B] extends [readonly unknown[]]
      ? never
      : [B] extends [number]
        ? number
        : [B] extends [boolean]
          ? boolean
          : [B] extends [string]
            ? IsMembers<B> extends true
              ? B
              : string
            : never
  : never;

/** The other side of a comparison: a value, or another field of the class. */
export type CheckOperand<T, F> = CheckValue<F> | { readonly field: CheckField<T> };

/**
 * The tests of one field, every one of which must hold. A field with no
 * value is not equal to a value, comes neither before nor after one, and is
 * not `in` a list; it is `notIn` each, and is `ne` a field that has one.
 */
export interface CheckTests<T, F> {
  /** The same value. */
  readonly eq?: CheckOperand<T, F>;
  /** Not the same: one side may have no value, and not both. */
  readonly ne?: CheckOperand<T, F>;
  /** After it. Numbers, times and days have an order, and text has none. */
  readonly gt?: CheckOperand<T, F>;
  /** After it, or the same. */
  readonly gte?: CheckOperand<T, F>;
  /** Before it. */
  readonly lt?: CheckOperand<T, F>;
  /** Before it, or the same. */
  readonly lte?: CheckOperand<T, F>;
  /** From the first to the second, and both count. */
  readonly between?: readonly [CheckOperand<T, F>, CheckOperand<T, F>];
  /** One of these. */
  readonly in?: readonly CheckValue<F>[];
  /** None of these. */
  readonly notIn?: readonly CheckValue<F>[];
  /** Has no value (`true`), or has one (`false`). An empty text and an empty list are values. */
  readonly isNull?: boolean;
}

/**
 * A condition over the fields of one value of `T`, all of which must hold:
 * a field maps to its tests, or to a value alone, which it must equal.
 */
export type CheckCondition<T> = {
  readonly [N in CheckField<T>]?: CheckValue<CheckFieldType<T, N>> | CheckTests<T, CheckFieldType<T, N>>;
} & {
  /** Every one of these holds. */
  readonly allOf?: readonly CheckCondition<T>[];
  /** One of these holds, or more. */
  readonly anyOf?: readonly CheckCondition<T>[];
  /** Which of several fields have a value, whatever it is. */
  readonly hasValue?: CheckHas<T>;
};

/** Two fields of `T` or more. */
export type CheckFields<T> = readonly [CheckField<T>, CheckField<T>, ...CheckField<T>[]];

/**
 * Says which of several fields have a value. Each list that is set must
 * hold.
 */
export interface CheckHas<T> {
  /** One of these fields has a value, and no other has. */
  readonly exactlyOne?: CheckFields<T>;
  /** These fields all have a value, or none has. */
  readonly allOrNone?: CheckFields<T>;
}

/** The options of `@check<T>`. */
export interface CheckConfig<T> {
  /**
   * Its own name, in snake_case. An error names it as its validator, a
   * translation finds the message by it, and the database's constraint is
   * `ck_<table>_<name>`.
   */
  readonly name: string;
  /** Which values it speaks about. Without it, about each one. */
  readonly when?: CheckCondition<T>;
  /** What must be true of them. */
  readonly require: CheckCondition<T>;
  /** The sentence a person reads when it is not. */
  readonly message: string;
}

/**
 * Says what must be true of one whole value of the class, across its
 * fields. `Validate` holds one field, a unique index several rows, and
 * `@stateMachine` a change.
 *
 * ```ts
 * @check<Grant>({
 *   name: "second_person",
 *   require: { approver: { ne: { field: "requester" } } },
 *   message: "Nobody approves their own access.",
 * })
 * @check<Grant>({
 *   name: "window",
 *   when: { startsAt: { isNull: false }, endsAt: { isNull: false } },
 *   require: { endsAt: { gt: { field: "startsAt" } } },
 *   message: "It has to end after it starts.",
 * })
 * @check<Grant>({
 *   name: "one_subject",
 *   require: { hasValue: { exactlyOne: ["connection", "group"] } },
 *   message: "Choose a connection or a group.",
 * })
 * export abstract class Grant {
 *   approver: Nullable<Relation<User>>;
 *   requester: Relation<User>;
 *   startsAt: Nullable<Temporal.DateTime>;
 *   endsAt: Nullable<Temporal.DateTime>;
 *   connection: Nullable<Relation<Connection>>;
 *   group: Nullable<Relation<Group>>;
 * }
 * ```
 *
 * Every generated validator judges a whole value once its fields hold by
 * themselves, and reports the message under each field `require` tests. On
 * a table of a DB service each row is held to it by a CHECK. A class that
 * extends another has its checks, and a `@source` view or input those whose
 * fields it holds; when a payload leaves one of them out, the write leaves
 * that field unchanged, and the database judges the row.
 *
 * Values compare by the field's type: numbers by every digit, times to the
 * millisecond, text letter by letter. The build refuses a comparison the
 * scalar library has no answer for, and a check that leaves open what a
 * field with no value means.
 */
export function check<T>(_config: CheckConfig<T>): ClassDecorator {
  return () => {};
}
