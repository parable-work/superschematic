// Type-level checks of what a link says beyond its target: ForeignKey, a plain
// ID that the database holds, the field of the target it is a value of, and
// the pairs of fields that hold the same value on both rows (within). Nothing
// imports this file: `bun run typecheck`, which `make ts` runs, checks it, and
// fails on an expected error (@ts-expect-error) that no longer errors.
import { check, type CheckValue, type Default, type Nullable } from "@superschematic/schema";
import type { ForeignKey, ForeignKeyOptions, Relation, RelationOptions } from "./index";

type UserID = string & { readonly __brand: "Identity.UserID" };

export abstract class House {
  id: string;
}

export abstract class Room {
  id: string;
  house: Relation<House>;
  door: string;
  email: Nullable<string>;
}

// A booking is of a room of its own house, and names the door it is opened by.
@check<Booking>({ name: "front_door", when: { door: { eq: "front" } }, require: { madeBy: { ne: "nobody" } }, message: "Say who opens it." })
export abstract class Booking {
  id: string;
  house: Relation<House>;
  room: Relation<Room, { within: { house: "house" } }>;
  before: Nullable<ForeignKey<string, Room, { onDelete: "SET NULL"; within: { house: "house" } }>>;
  door: ForeignKey<string, Room, { onDelete: "CASCADE"; value: "door"; within: { house: "house" } }>;
  first: Default<ForeignKey<string, Room, { onDelete: "SET DEFAULT" }>, "00000000-0000-4000-8000-000000000001">;
  madeBy: ForeignKey<UserID, House, { onDelete: "NO ACTION" }>;
}

// The field stays the ID that it is, and a check compares it with a text.
export const reads = (booking: Booking): UserID => booking.madeBy;
export const door: CheckValue<Booking["door"]> = "front";

// @ts-expect-error a plain ID says what a delete of the row it names does
export const silent: ForeignKeyOptions<Room> = { within: { house: "house" } };
// @ts-expect-error no field of the target has this name
export const value: ForeignKeyOptions<Room> = { onDelete: "CASCADE", value: "doors" };
// @ts-expect-error a pair names a field of the target
export const pair: RelationOptions<Room> = { within: { house: "houses" } };
// @ts-expect-error a relation holds the key of its target
export const relation: RelationOptions<Room> = { onDelete: "CASCADE", value: "door" };
// The field on this side is any name: the loader knows the class.
export const own: RelationOptions<Room> = { within: { building: "house" } };
