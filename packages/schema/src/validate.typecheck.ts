// Type-level checks of Validate's in. Nothing imports this file: `bun run
// typecheck`, which `make ts` runs, checks it, and fails on an expected
// error (@ts-expect-error) that no longer errors.
import type { Default, Nullable, Validate } from "./wrappers";

type Email = string & { readonly __brand: "Contact.Email" };

enum Channel {
  Email = "email",
  Push = "push",
  Phone = "phone",
}

export abstract class Message {
  first: Validate<Channel, { in: [Channel.Email, Channel.Push] }>;
  second: Default<Nullable<Validate<Channel, { in: [Channel.Push] }>>, Channel.Push>;
  third: Validate<Default<Channel, Channel.Push>, { in: [Channel.Push] }>;
  // @ts-expect-error a member's text is not the member
  byText: Validate<Channel, { in: ["email"] }>;
  // @ts-expect-error a text has no members
  text: Validate<string, { in: ["a"] }>;
  // @ts-expect-error and nor has a scalar that is one
  address: Validate<Email, { in: [Email] }>;
}
