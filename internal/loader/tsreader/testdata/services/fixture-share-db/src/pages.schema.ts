import { Contact, Identity, Temporal } from "superscalar";
import { Nullable, Validate } from "@superschematic/schema";
import { AutoGenerate, Comments, Ordered, Relation, RichText, Tree, User, audience, block, invitations, key, mentions, notifier, queue, references, searchable, shareLinks, tenant, tenantMembers, unique } from "@superschematic/db";

// A tenant, resolved from the request's host.
@tenant({ hostField: "host" })
export abstract class Workspace {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  host: string;
}

// Who belongs to a tenant, a guest of it among them.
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

// The links pages are opened by, and the addresses invited to them, whose
// fields the build fills.
@shareLinks()
export abstract class ShareLink {}

@invitations()
export abstract class Invitation {}

// What the notifier keeps, which the build fills (D153).
@notifier("inbox")
export abstract class Notice {}

@notifier("deliveries")
export abstract class Delivery {}

@notifier("routes")
export abstract class NoticeRoute {}

@queue()
@notifier("dispatch")
export abstract class NoticeWork {}

// One message for each write of a page whose documents mention someone new.
@queue()
export abstract class PageMentions {}

// One message per page whose words changed.
@queue()
export abstract class SearchIndexing {}

// Another page, shown as a card.
@block({ content: "none" })
export abstract class PageCard {
  page: Relation<Page>;
}

// A page under another or at the top, whom its parent's readers see and its
// own lists add to. It may be public, opened by a link, or shared with an
// address that has no account yet, and it tells the people it mentions.
@audience<Page>({
  inheritFrom: "parent",
  default: "private",
  levels: ["read", "comment", "edit"],
  sharePermission: "pages.share",
  public: true,
  links: ShareLink
})
@references<Page>({ tables: [Page] })
@searchable<Page>({ title: "title", body: "body", queue: SearchIndexing })
@mentions<Page>({ people: Person, queue: PageMentions })
export abstract class Page
  implements
    Comments<Page, {}>,
    Tree<Page, { parent: "parent"; order: "rank"; label: "title"; trash: { purgeAfterDays: 30 } }>
{
  @key
  id: AutoGenerate<Identity.UUID>;

  title: Validate<string, { minLength: 1; maxLength: 200 }>;

  body?: RichText<{ blocks: [PageCard] }>;

  // A second document, whose mentions are the page's too.
  aside?: RichText;

  parent: Nullable<Relation<Page, { onDelete: "SET NULL" }>>;

  rank: Ordered<{ within: "parent" }>;

  createdAt: Temporal.DateTime;

  createdBy: Identity.UUID;

  updatedAt: Nullable<Temporal.DateTime>;

  updatedBy: Nullable<Identity.UUID>;

  deletedAt: Nullable<Temporal.DateTime>;

  deletedBy: Nullable<Identity.UUID>;
}

// A list that its owner may open to everyone, with no levels, no links and
// no public rows: what a guest and a link meet beside the pages.
@audience<Board>({ default: "everyone" })
export abstract class Board {
  @key
  id: AutoGenerate<Identity.UUID>;

  title: string;

  createdBy: Identity.UUID;
}

// A note, which a link opens and an address may be invited to, and which is
// never public: everyone is every signed-in caller who is no guest, and a
// guest or a link sees the notes that name them.
@audience<Note>({ default: "everyone", levels: ["read", "edit"], sharePermission: "pages.share", links: ShareLink })
export abstract class Note {
  @key
  id: AutoGenerate<Identity.UUID>;

  title: string;

  createdBy: Identity.UUID;
}
