import { Contact, Identity, Temporal } from "superscalar";
import { Nullable } from "@superschematic/schema";
import {
  AutoGenerate,
  Collaborative,
  Mergeable,
  Relation,
  RichText,
  StateRules,
  User,
  Workflow,
  audience,
  block,
  key,
  mentions,
  notifier,
  queue,
  references,
  unique
} from "@superschematic/db";

// A person who signs in, and whom a document mentions. Two accounts of one
// person merge.
export abstract class Person implements User<{ login: "email"; name: "name" }>, Mergeable {
  @key id: AutoGenerate<Identity.UUID>;
  @unique email: Contact.Email;
  name: string;
}

@notifier("inbox")
export abstract class Notice {}

@notifier("deliveries")
export abstract class Delivery {}

@notifier("routes")
export abstract class NoticeRoute {}

@queue()
@notifier("dispatch")
export abstract class NoticeWork {}

// One message for each write whose documents mention someone new.
@queue()
export abstract class PageMentions {}

@queue()
export abstract class BoardMentions {}

// A topic, which documents link to, mention and hold in a block. It may sit
// under another.
export abstract class Topic implements Mergeable {
  @key id: AutoGenerate<Identity.UUID>;
  title: string;
  parent?: Relation<Topic>;
}

// A term, whose key a document writes one way.
export abstract class Term implements Mergeable {
  @key slug: string;
  title: string;
}

// Two topics shown side by side.
@block({ content: "none" })
export abstract class TopicCard {
  topic: Relation<Topic>;
  beside?: Relation<Topic>;
}

// A page a repository writes, its owner's to change. A page may merge into
// another, and pages link to each other.
@audience<Page>({ owner: "owner", default: "private" })
@references<Page>({ tables: [Topic, Term, Person, Page] })
@mentions<Page>({ people: Person, queue: PageMentions })
export abstract class Page implements Mergeable {
  @key id: AutoGenerate<Identity.UUID>;
  title: string;
  owner: Identity.UUID;
  body?: RichText<{ blocks: [TopicCard] }>;
  aside?: RichText;
  createdBy: Identity.UUID;
  updatedBy: Nullable<Identity.UUID>;
  updatedAt: Temporal.DateTime;
  deletedAt?: Temporal.DateTime;
}

// A board its editors write together, whose documents freeze once it is
// archived. Its notes are no part of the draft.
@audience<Board>({ owner: "owner", default: "private" })
@references<Board>({ tables: [Topic, Term, Person] })
@mentions<Board>({ people: Person, queue: BoardMentions })
export abstract class Board
  implements
    Collaborative<Board, { fields: ["title", "body", "plan"] }>,
    StateRules<Board, { states: { archived: { frozen: ["body", "plan"] } } }>
{
  @key id: AutoGenerate<Identity.UUID>;
  title: string;
  owner: Identity.UUID;
  body?: RichText<{ blocks: [TopicCard] }>;
  plan?: RichText;
  notes?: RichText;
  createdBy: Identity.UUID;
  updatedBy: Nullable<Identity.UUID>;
  updatedAt: Temporal.DateTime;
  deletedAt?: Temporal.DateTime;
  status: Workflow<{
    states: ["open", "archived"];
    transitions: [{ from: "open"; to: "archived" }, { from: "archived"; to: "open" }];
  }>;
}
