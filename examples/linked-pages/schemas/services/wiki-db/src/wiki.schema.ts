import { Identity, Temporal } from "superscalar";
import { Validate } from "@superschematic/schema";
import { AutoGenerate, Collaborative, Comments, Relation, RichText, block, key, queue, references, searchable } from "@superschematic/db";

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
// references, so each page lists the pages that link to it.
@references<Page>({ tables: [Page] })
@searchable<Page>({ title: "title", body: "body", queue: SearchIndexing })
export abstract class Page implements Collaborative<Page, { fields: ["body"] }>, Comments<Page, {}> {
  @key id: AutoGenerate<Identity.UUID>;
  title: Validate<string, { minLength: 1; maxLength: 200 }>;
  body?: RichText<{ blocks: [PageCard] }>;
  updatedAt: Temporal.DateTime;
}
