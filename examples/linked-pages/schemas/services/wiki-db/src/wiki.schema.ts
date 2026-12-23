import { Identity, Temporal } from "superscalar";
import { Nullable, Validate } from "@superschematic/schema";
import { AutoGenerate, Collaborative, Comments, Ordered, Relation, RichText, Tree, block, key, queue, references, searchable } from "@superschematic/db";

// One message per page whose text changed. The build fills its fields, and
// the server's worker indexes the page.
@queue()
export abstract class SearchIndexing {}

// A block of the wiki's own: another page, shown as a card with a line on
// why it matters here.
@block({ content: "none" })
export abstract class PageCard {
  page: Relation<Page>;
  note?: Validate<string, { maxLength: 200 }>;
}

// A page people write together. The rows its body links to are its
// references, so each page lists the pages that link to it. A page may have
// pages under it, in an order people set. A delete takes them along to the
// trash, where they stay for 30 days.
@references<Page>({ tables: [Page] })
@searchable<Page>({ title: "title", body: "body", queue: SearchIndexing })
export abstract class Page
  implements
    Collaborative<Page, { fields: ["body"] }>,
    Comments<Page, {}>,
    Tree<Page, { parent: "parent"; order: "rank"; label: "title"; trash: { purgeAfterDays: 30 } }>
{
  @key id: AutoGenerate<Identity.UUID>;
  title: Validate<string, { minLength: 1; maxLength: 200 }>;
  body?: RichText<{ blocks: [PageCard] }>;
  parent: Nullable<Relation<Page, { onDelete: "SET NULL" }>>;
  rank: Ordered<{ within: "parent" }>;
  updatedAt: Temporal.DateTime;
  deletedAt: Nullable<Temporal.DateTime>;
  deletedBy: Nullable<Identity.UUID>;
}
