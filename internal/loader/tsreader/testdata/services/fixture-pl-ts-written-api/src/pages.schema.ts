import { Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { Authenticated, HttpMethod, auth, behaviorOperations, rest, source, tableOperation } from "@superschematic/api";
import { Page } from "@schemas/fixture-pl-ts-written-db";

@source(Page)
export abstract class PageView {
  id: Identity.UUID;
  title: string;
}

@source(Page)
export abstract class CreatePageInput {
  title: string;
  audience: Nullable<string>;
  audienceNamed: Nullable<Identity.UUID[]>;
}

export class Pages extends Authenticated {
  @rest(HttpMethod.GET, "pages/{id}")
  @tableOperation()
  getPage(id: Identity.UUID): PageView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "pages")
  @tableOperation()
  createPage(input: CreatePageInput): PageView {
    throw new Error("schema declaration only");
  }
}

// The page's draft, of which a link alone reads what its page shows.
@behaviorOperations(Page)
@auth
export abstract class PageActions {}
