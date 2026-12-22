import { Identity, Temporal } from "superscalar";
import { RichText } from "@superschematic/schema";
import { Authenticated, HttpMethod, auth, behaviorOperations, paginated, rest, rowFeatureOperations, source, tableOperation } from "@superschematic/api";
import { Page } from "@schemas/wiki-db";

@source(Page)
export abstract class PageView {
  id: Identity.UUID;
  title: string;
  body?: RichText;
  updatedAt: Temporal.DateTime;
}

@source(Page)
export abstract class PageTitle {
  id: Identity.UUID;
  title: string;
}

@source(Page)
export abstract class CreatePageInput {
  title: string;
  body?: RichText;
}

@source(Page)
export abstract class UpdatePageInput {
  title?: string;
}

// A page's own operations, which the build serves.
export class Pages extends Authenticated {
  @rest(HttpMethod.GET, "pages")
  @paginated({ defaultLimit: 100 })
  @tableOperation()
  listPages(): PageTitle[] {
    throw new Error("schema declaration only");
  }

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

  @rest(HttpMethod.PATCH, "pages/{id}")
  @tableOperation()
  updatePage(id: Identity.UUID, input: UpdatePageInput): PageView {
    throw new Error("schema declaration only");
  }
}

// The page's draft, which people edit together, and its comments.
@behaviorOperations(Page)
@auth
export abstract class PageActions {}

// The pages a page links to, and those that link to it.
@rowFeatureOperations(Page, { operations: ["references", "backlinks"] })
@auth
export abstract class PageLinks {}
