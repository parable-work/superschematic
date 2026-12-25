import { Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { Authenticated, HttpMethod, auth, importer, rest, source, tableOperation, worker } from "@superschematic/api";
import { ImportWork, Page } from "@schemas/fixture-pl-go-import-db";

// A page as its readers see it.
@source(Page)
export abstract class PageView {
  id: Identity.UUID;
  handle: string;
}

// What a caller sets to make a page, and whom it shares it with.
@source(Page)
export abstract class CreatePageInput {
  handle: string;
  owner: Identity.UUID;
  audience: Nullable<string>;
  audienceNamed: Nullable<Identity.UUID[]>;
  audienceEdit: Nullable<Identity.UUID[]>;
}

export class Pages extends Authenticated {
  // A new page.
  @rest(HttpMethod.POST, "pages")
  @tableOperation()
  createPage(input: CreatePageInput): PageView {
    throw new Error("schema declaration only");
  }
}

// Pages from a file, each with its owner.
@importer<Page>({ key: "handle", fields: ["handle", "owner"] })
@auth
export abstract class PageImports {}

// Settles the lines of every import.
@worker({ queue: ImportWork, concurrency: 2 })
export abstract class RunImports {}
