import { Contact, Identity } from "superscalar";
import { Default } from "@superschematic/schema";
import { AutoGenerate, User, key, notifier, queue, seedRows, shareLinks, unique } from "@superschematic/db";

// Who uses the wiki. A guest reads the pages that name them and the public
// ones, and never what is for everyone who signs in.
export abstract class Person implements User<{ login: "email"; name: "name"; guest: "guest" }> {
  @key id: AutoGenerate<Identity.UUID>;
  @unique email: Contact.Email;
  name: string;
  guest: Default<boolean, false>;
}

// The links that open a page. The build fills its fields, as it does those
// of every empty class here. It keeps a link's token as a hash alone.
@shareLinks()
export abstract class ShareLink {}

// One message for each write that mentions someone new in a page.
@queue()
export abstract class PageMentions {}

// What the notifier keeps: each person's notices, what it sends, and the
// work it has to do.
@notifier("inbox")
export abstract class Notice {}

@notifier("deliveries")
export abstract class Delivery {}

@queue()
@notifier("dispatch")
export abstract class NoticeWork {}

// Whom an event is told to: a mention, to the person it names.
@seedRows<NoticeRoute>([{ name: "Mentions", eventKind: "page.mentioned", recipients: [{ payload: "subjects" }] }], { key: ["name"] })
@notifier("routes")
export abstract class NoticeRoute {}
