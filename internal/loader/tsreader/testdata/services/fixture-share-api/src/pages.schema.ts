import { Generic, Identity } from "superscalar";
import { Nullable, RichText } from "@superschematic/schema";
import { Authenticated, FilterBy, HttpMethod, auth, behaviorOperations, behaviorWorker, invitationOperations, linkAccess, paginated, publicRoute, requirePermission, rest, rowFeatureOperations, shareLinkOperations, source, tableOperation } from "@superschematic/api";
import { Board, Note, Page } from "@schemas/fixture-share-db";

// A page as its readers see it.
@source(Page)
export abstract class PageView {
  id: Identity.UUID;
  parentId: Nullable<Identity.UUID>;
  title: string;
  body?: RichText;
  audience: string;
}

// What a caller sets to make a page, and whom it shares it with.
@source(Page)
export abstract class CreatePageInput {
  parentId: Nullable<Identity.UUID>;
  title: string;
  body?: RichText;
  audience: Nullable<string>;
  audienceNamed: Nullable<Identity.UUID[]>;
  audienceComment: Nullable<Identity.UUID[]>;
  audienceEdit: Nullable<Identity.UUID[]>;
}

// What a caller may change of a page.
@source(Page)
export abstract class UpdatePageInput {
  title: Nullable<string>;
  body?: RichText;
  audience: Nullable<string>;
}

// How many pages a caller sees.
export abstract class PageCount {
  count: Generic.Int64;
}

// The pages: a link alone reads them as far as it opens them, and changes
// none.
export class Pages extends Authenticated {
  @rest(HttpMethod.GET, "pages")
  @paginated({ defaultLimit: 100 })
  @tableOperation({ export: true })
  listPages(where: FilterBy<PageView, ["parentId"], { within: "parent.id" }>): PageView[] {
    throw new Error("schema declaration only");
  }

  // The trash, which needs a person.
  @rest(HttpMethod.GET, "trash/pages")
  @paginated({ defaultLimit: 100 })
  @tableOperation({ deleted: true })
  listDeletedPages(): PageView[] {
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

  @rest(HttpMethod.DELETE, "pages/{id}")
  @tableOperation()
  deletePage(id: Identity.UUID): PageView {
    throw new Error("schema declaration only");
  }

  // Code of the project's own that a link may reach.
  @rest(HttpMethod.GET, "pages/count")
  @linkAccess()
  countPages(): PageCount {
    throw new Error("schema declaration only");
  }

  // Code of the project's own that says nothing of links, so none reaches it.
  @rest(HttpMethod.GET, "pages/recent")
  recentPages(): PageCount {
    throw new Error("schema declaration only");
  }

  // A read that checks a permission, which no link holds.
  @rest(HttpMethod.GET, "admin/pages/{id}")
  @requirePermission(["pages.admin"])
  @tableOperation()
  adminPage(id: Identity.UUID): PageView {
    throw new Error("schema declaration only");
  }
}

// The public pages, with no caller at all.
export class Site {
  @publicRoute
  @rest(HttpMethod.GET, "site/pages/{id}")
  @tableOperation()
  sitePage(id: Identity.UUID): PageView {
    throw new Error("schema declaration only");
  }
}

// What the page's behaviors do.
@behaviorOperations(Page)
@auth
export abstract class PageActions {}

// Whoever may edit a page reads whom it mentions, and whoever reads it what
// they may do with it.
@rowFeatureOperations(Page)
@auth
export abstract class PageFeatures {}

// What a caller may do with a note, whose levels have no comment.
@rowFeatureOperations(Note, { operations: ["access"] })
@auth
export abstract class NoteFeatures {}

@shareLinkOperations(Page)
@auth
export abstract class PageLinks {}

@invitationOperations(Page)
@auth
export abstract class PageInvitations {}

// Deletes a page for good once its thirty days in the trash are over.
@behaviorWorker(Page)
export abstract class PageTimers {}

// A board, of a table no link opens and no guest sees everyone's rows of.
@source(Board)
export abstract class BoardView {
  id: Identity.UUID;
  title: string;
}

export class Boards extends Authenticated {
  @rest(HttpMethod.GET, "boards")
  @paginated({ defaultLimit: 100 })
  @tableOperation()
  listBoards(): BoardView[] {
    throw new Error("schema declaration only");
  }
}

// A note, of a table links open and none of whose rows is public.
@source(Note)
export abstract class NoteView {
  id: Identity.UUID;
  title: string;
  audience: string;
}

// What a caller sets to make a note, and whom it shares it with.
@source(Note)
export abstract class CreateNoteInput {
  title: string;
  audience: Nullable<string>;
  audienceNamed: Nullable<Identity.UUID[]>;
  audienceEdit: Nullable<Identity.UUID[]>;
}

export class Notes extends Authenticated {
  @rest(HttpMethod.GET, "notes")
  @paginated({ defaultLimit: 100 })
  @tableOperation()
  listNotes(): NoteView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "notes/{id}")
  @tableOperation()
  getNote(id: Identity.UUID): NoteView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "notes")
  @tableOperation()
  createNote(input: CreateNoteInput): NoteView {
    throw new Error("schema declaration only");
  }
}

@shareLinkOperations(Note)
@auth
export abstract class NoteLinks {}

@invitationOperations(Note)
@auth
export abstract class NoteInvitations {}
