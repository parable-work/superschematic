import { Contact, Identity } from "superscalar";
import { AutoGenerate, Moderation, Relation, User, UserRole, audience, key, moderation, unique } from "@superschematic/db";

// A member, who signs in with their email address.
export abstract class Member implements User<{ login: "email"; name: "displayName" }> {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  email: Contact.Email;

  displayName: Identity.Name;
}

// A named set of permissions members hold: what a moderator's peer is told
// by.
export abstract class GuildRole implements UserRole {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  name: string;

  permissions: string[];
}

// A notice, whose author is a member rather than its createdBy.
export abstract class Notice
  implements
    Moderation<
      Notice,
      {
        reasons: ["spam"];
        moderatorPermission: "moderation.act";
        ownerPermission: "moderation.owner";
        tombstoneField: "body";
        authorField: "author";
      }
    >
{
  @key
  id: AutoGenerate<Identity.UUID>;

  author: Relation<Member>;
  body: string;
}

// A letter, which its owner alone reads (D156): no one else may report it,
// and a moderator still acts on it.
@audience<Letter>({ owner: "createdBy", default: "private" })
export abstract class Letter
  implements
    Moderation<
      Letter,
      { reasons: ["spam"]; moderatorPermission: "moderation.act"; tombstoneField: "body"; authorField: "createdBy" }
    >
{
  @key
  id: AutoGenerate<Identity.UUID>;

  body: string;
  createdBy: Identity.UUID;
}

@moderation("reports")
export abstract class NoticeReport {}

@moderation("restrictions")
export abstract class NoticeRestriction {}

@moderation("audit")
export abstract class NoticeDecision {}
