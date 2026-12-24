import { Identity, Temporal } from "superscalar";
import { Nullable, RichText } from "@superschematic/schema";
import { Authenticated, FilterBy, HttpMethod, RefersTo, auth, behaviorOperations, behaviorWorker, paginated, rest, rowFeatureOperations, source, tableOperation } from "@superschematic/api";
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
  parentId: Nullable<RefersTo<Identity.UUID, PageTitle>>;
}

// A page in the trash.
@source(Page)
export abstract class DeletedPage {
  id: Identity.UUID;
  title: string;
  deletedAt: Nullable<Temporal.DateTime>;
  deletedBy: Nullable<Identity.UUID>;
}

@source(Page)
export abstract class CreatePageInput {
  title: string;
  body?: RichText;
  parentId?: RefersTo<Identity.UUID, PageTitle>;
}

@source(Page)
export abstract class UpdatePageInput {
  title?: string;
}

// Where a page comes back. Without a parent it is the one it had.
@source(Page)
export abstract class RestorePageInput {
  parentId?: RefersTo<Identity.UUID, PageTitle>;
}

// A page's own operations, which the build serves.
export class Pages extends Authenticated {
  // Pages in the order people set. filter[parentId]=<id> keeps those under
  // one page, and filter[parentId][isNull]=true those at the top.
  @rest(HttpMethod.GET, "pages")
  @paginated({ defaultLimit: 100 })
  @tableOperation()
  listPages(where: FilterBy<PageTitle, ["parentId"]>): PageTitle[] {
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

  // Puts a page in the trash, with the pages under it.
  @rest(HttpMethod.DELETE, "pages/{id}")
  @tableOperation()
  deletePage(id: Identity.UUID): PageTitle {
    throw new Error("schema declaration only");
  }

  // The trash, the last deleted first: one entry for each delete.
  @rest(HttpMethod.GET, "trash/pages")
  @paginated({ defaultLimit: 100 })
  @tableOperation({ deleted: true })
  listDeletedPages(): DeletedPage[] {
    throw new Error("schema declaration only");
  }

  // Brings a page back, with the pages its delete took along.
  @rest(HttpMethod.POST, "pages/{id}/restore")
  @tableOperation()
  restorePage(id: Identity.UUID, input: RestorePageInput): PageTitle {
    throw new Error("schema declaration only");
  }
}

// What the page's behaviors do: its draft, which people edit together, its
// comments, its versions, and its place among the pages.
@behaviorOperations(Page)
@auth
export abstract class PageActions {}

// The pages a page links to, and those that link to it.
@rowFeatureOperations(Page, { operations: ["references", "backlinks"] })
@auth
export abstract class PageLinks {}

// Deletes a page for good once its 30 days in the trash are over, and a
// version nobody named once its 90 days are.
@behaviorWorker(Page)
export abstract class PageTimers {}
