import { Contact, Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { AutoGenerate, Collaborative, Lease, RichText, User, audience, key, mentions, notifier, queue, shareLinks, tenant, tenantMembers, unique } from "@superschematic/db";

@tenant({ hostField: "host" })
export abstract class Workspace {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  host: string;
}

// The people of a workspace, a guest of it or not.
@tenantMembers({ guests: true })
export abstract class Member {}

// A person who signs in.
export abstract class Person implements User<{ login: "email"; name: "name" }> {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  email: Contact.Email;

  name: string;
}

@shareLinks()
export abstract class ShareLink {}

@notifier("inbox")
export abstract class Notice {}

@notifier("deliveries")
export abstract class Delivery {}

@notifier("routes")
export abstract class NoticeRoute {}

@queue()
@notifier("dispatch")
export abstract class NoticeWork {}

// One message for each write of a page that mentions someone new.
@queue()
export abstract class PageMentions {}

@queue()
export abstract class MemoMentions {}

// A page its editors write together, which tells the people it mentions.
@audience<Page>({ default: "private", levels: ["read", "comment", "edit"], public: true, links: ShareLink })
@mentions<Page>({ people: Person, queue: PageMentions })
export abstract class Page implements Collaborative<Page, { fields: ["title", "body"] }> {
  @key
  id: AutoGenerate<Identity.UUID>;

  title: string;

  body?: RichText;

  createdBy: Identity.UUID;

  updatedBy: Nullable<Identity.UUID>;
}

// The same, whose operations take the preconditions of its Lease.
@audience<Memo>({ default: "private" })
@mentions<Memo>({ people: Person, queue: MemoMentions })
export abstract class Memo implements Collaborative<Memo, { fields: ["title", "body"] }>, Lease<Memo, {}> {
  @key
  id: AutoGenerate<Identity.UUID>;

  title: string;

  body?: RichText;

  createdBy: Identity.UUID;

  updatedBy: Nullable<Identity.UUID>;
}
