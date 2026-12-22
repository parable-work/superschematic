import { Generic, Identity, Temporal } from "superscalar";
import {
  AutoGenerate,
  Collaborative,
  Relation,
  RichText,
  audience,
  block,
  key,
  queue,
  references,
  searchable
} from "@superschematic/db";

// One message per row whose indexed text changed, which the build fills.
@queue()
export abstract class SearchIndexing {}

// One message per reference a target's delete cleared, which the build
// fills.
@queue()
export abstract class ReferenceCleared {}

// Tables a page points at, with a key of each kind.
export abstract class Invoice {
  @key id: AutoGenerate<Identity.UUID>;
  number: string;
  deletedAt?: Temporal.DateTime;
}

export abstract class Topic {
  @key slug: string;
  title: string;
}

export abstract class Release {
  @key number: Generic.Int64;
  title: string;
}

// A table no page may point at: a document that names a row of it keeps no
// reference to it.
export abstract class Vault {
  @key id: AutoGenerate<Identity.UUID>;
  title: string;
}

// An invoice shown in a page, and the one it replaces.
@block({ content: "none" })
export abstract class InvoiceCard {
  invoice: Relation<Invoice>;
  replaces?: Relation<Invoice>;
  vault?: Relation<Vault>;
}

// A page, which its owner may keep to themselves, found by the words of its
// document, whose links are references of the page.
@audience<Page>({ owner: "owner" })
@references<Page>({ tables: [Page, Invoice, Topic, Release], cleared: ReferenceCleared, maxPerRow: 3 })
@searchable<Page>({ title: "title", body: ["summary", "body"], queue: SearchIndexing })
export abstract class Page {
  @key id: AutoGenerate<Identity.UUID>;
  title: string;
  summary?: string;
  body?: RichText<{ blocks: [InvoiceCard] }>;
  // A second document, whose references are the page's too.
  aside?: RichText;
  owner: Identity.UUID;
  deletedAt?: Temporal.DateTime;
}

// A page its editors write together (#697).
@references<Board>({ tables: [Page] })
export abstract class Board implements Collaborative<Board, { fields: ["body"] }> {
  @key id: AutoGenerate<Identity.UUID>;
  title: string;
  body?: RichText;
}
