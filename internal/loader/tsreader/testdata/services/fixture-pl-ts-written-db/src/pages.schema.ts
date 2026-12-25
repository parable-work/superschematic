import { Contact, Identity } from "superscalar";
import { Default, Nullable } from "@superschematic/schema";
import { AutoGenerate, Collaborative, Relation, RichText, User, audience, key, mentions, notifier, queue, shareLinks, unique } from "@superschematic/db";

// A person who signs in, a guest or not.
export abstract class Person implements User<{ login: "email"; name: "name"; guest: "guest" }> {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  email: Contact.Email;

  name: string;

  guest: Default<boolean, false>;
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

// One message for each write of a page whose document mentions someone new.
@queue()
export abstract class PageMentions {}

// A page its editors write together, under another or at the top, which
// tells the people it mentions.
@audience<Page>({ inheritFrom: "parent", default: "private", levels: ["read", "comment", "edit"], public: true, links: ShareLink })
@mentions<Page>({ people: Person, queue: PageMentions })
export abstract class Page implements Collaborative<Page, { fields: ["title", "body"] }> {
  @key
  id: AutoGenerate<Identity.UUID>;

  title: string;

  body?: RichText;

  parent: Nullable<Relation<Page, { onDelete: "SET NULL" }>>;

  createdBy: Identity.UUID;

  updatedBy: Nullable<Identity.UUID>;
}
