import { Identity, Temporal } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { Authenticated, FilterBy, HttpMethod, auth, behaviorOperations, behaviorWorker, paginated, rest, source, tableOperation } from "@superschematic/api";
import { Page, Section } from "@schemas/fixture-pt-servers-db";

// A page as its readers see it, in the tree and in the trash.
@source(Page)
export abstract class PageView {
  id: Identity.UUID;
  parentId: Nullable<Identity.UUID>;
  title: string;
  deletedAt: Nullable<Temporal.DateTime>;
  deletedBy: Nullable<Identity.UUID>;
}

// What a caller sets to make a page, and whom it shares it with.
@source(Page)
export abstract class CreatePageInput {
  parentId: Nullable<Identity.UUID>;
  title: string;
  audience: Nullable<string>;
  audienceNamed: Nullable<Identity.UUID[]>;
  audienceEdit: Nullable<Identity.UUID[]>;
}

// What a caller may change of a page, and set as it restores one.
@source(Page)
export abstract class PlacePageInput {
  parentId: Nullable<Identity.UUID>;
  title: Nullable<string>;
}

export class Pages extends Authenticated {
  // The live pages, in the order people set.
  @rest(HttpMethod.GET, "pages")
  @paginated({ defaultLimit: 100 })
  @tableOperation()
  listPages(where: FilterBy<PageView, ["parentId"]>): PageView[] {
    throw new Error("schema declaration only");
  }

  // The trash, the last deleted first: one entry for each delete.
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
  updatePage(id: Identity.UUID, input: PlacePageInput): PageView {
    throw new Error("schema declaration only");
  }

  // Puts a page in the trash, with the pages below it.
  @rest(HttpMethod.DELETE, "pages/{id}")
  @tableOperation()
  deletePage(id: Identity.UUID): PageView {
    throw new Error("schema declaration only");
  }

  // Brings a page back, with the pages its delete took along.
  @rest(HttpMethod.POST, "pages/{id}/restore")
  @tableOperation()
  restorePage(id: Identity.UUID, input: PlacePageInput): PageView {
    throw new Error("schema declaration only");
  }
}

// What Tree and Ordered do with a page.
@behaviorOperations(Page)
@auth
export abstract class PageActions {}

// Deletes a page for good once its thirty days in the trash are over.
@behaviorWorker(Page)
export abstract class PageTimers {}

// A section as its readers see it, in the tree and in the trash.
@source(Section)
export abstract class SectionView {
  id: Identity.UUID;
  parentId: Nullable<Identity.UUID>;
  title: string;
  deletedAt: Nullable<Temporal.DateTime>;
  deletedBy: Nullable<Identity.UUID>;
}

// What a caller sets to make a section.
@source(Section)
export abstract class CreateSectionInput {
  parentId: Nullable<Identity.UUID>;
  title: string;
}

// What a caller may change of a section, and set as it restores one.
@source(Section)
export abstract class PlaceSectionInput {
  parentId: Nullable<Identity.UUID>;
  title: Nullable<string>;
}

export class Sections extends Authenticated {
  // The live sections, in the order people set.
  @rest(HttpMethod.GET, "sections")
  @paginated({ defaultLimit: 100 })
  @tableOperation()
  listSections(where: FilterBy<SectionView, ["parentId"]>): SectionView[] {
    throw new Error("schema declaration only");
  }

  // The trash, the last deleted first: one entry for each delete.
  @rest(HttpMethod.GET, "trash/sections")
  @paginated({ defaultLimit: 100 })
  @tableOperation({ deleted: true })
  listDeletedSections(): SectionView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "sections/{id}")
  @tableOperation()
  getSection(id: Identity.UUID): SectionView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "sections")
  @tableOperation()
  createSection(input: CreateSectionInput): SectionView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "sections/{id}")
  @tableOperation()
  updateSection(id: Identity.UUID, input: PlaceSectionInput): SectionView {
    throw new Error("schema declaration only");
  }

  // Puts a section in the trash, with the sections below it.
  @rest(HttpMethod.DELETE, "sections/{id}")
  @tableOperation()
  deleteSection(id: Identity.UUID): SectionView {
    throw new Error("schema declaration only");
  }

  // Brings a section back, with the sections its delete took along.
  @rest(HttpMethod.POST, "sections/{id}/restore")
  @tableOperation()
  restoreSection(id: Identity.UUID, input: PlaceSectionInput): SectionView {
    throw new Error("schema declaration only");
  }
}

// What Tree and Ordered do with a section.
@behaviorOperations(Section)
@auth
export abstract class SectionActions {}

// Deletes a section for good once its thirty days in the trash are over.
@behaviorWorker(Section)
export abstract class SectionTimers {}
