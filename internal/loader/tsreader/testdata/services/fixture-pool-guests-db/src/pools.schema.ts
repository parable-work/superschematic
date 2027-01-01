import { Contact, Generic, Identity } from "superscalar";
import { Default } from "@superschematic/schema";
import { AutoGenerate, Pool, User, audience, key, unique } from "@superschematic/db";

// A person who signs in, a guest or not.
export abstract class Person implements User<{ login: "email"; name: "name"; guest: "guest" }> {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  email: Contact.Email;

  name: string;

  guest: Default<boolean, false>;
}

// A runner work is picked onto, its owner's alone unless it says otherwise.
// It is never public and no link opens it, so its everyone is every caller
// but a guest.
@audience<Runner>({ owner: "owner", default: "private" })
export abstract class Runner implements Pool<Runner, { order: "rank" }> {
  @key
  id: AutoGenerate<Identity.UUID>;
  owner: Identity.UUID;
  rank: Generic.Int64;
}

// A desk work is picked onto, which may be public: its everyone is the
// members, whom its lists hold by the members' id.
@audience<Desk>({ owner: "owner", default: "private", levels: ["read", "edit"], public: true })
export abstract class Desk implements Pool<Desk, { order: "rank" }> {
  @key
  id: AutoGenerate<Identity.UUID>;
  owner: Identity.UUID;
  rank: Generic.Int64;
}
