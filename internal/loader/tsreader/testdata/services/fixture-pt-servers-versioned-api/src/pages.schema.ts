import { Identity, Temporal } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { Authenticated, FilterBy, HttpMethod, auth, behaviorOperations, behaviorWorker, paginated, rest, source, tableOperation } from "@superschematic/api";
import { Chapter } from "@schemas/fixture-pt-servers-versioned-db";

// A chapter as its readers see it, in the tree and in the trash.
@source(Chapter)
export abstract class ChapterView {
  id: Identity.UUID;
  parentId: Nullable<Identity.UUID>;
  title: string;
  deletedAt: Nullable<Temporal.DateTime>;
  deletedBy: Nullable<Identity.UUID>;
}

// What a caller sets to make a chapter.
@source(Chapter)
export abstract class CreateChapterInput {
  parentId: Nullable<Identity.UUID>;
  title: string;
}

// What a caller may change of a chapter, and set as it restores one.
@source(Chapter)
export abstract class PlaceChapterInput {
  parentId: Nullable<Identity.UUID>;
  title: Nullable<string>;
}

export class Chapters extends Authenticated {
  // The live chapters, in the order people set.
  @rest(HttpMethod.GET, "chapters")
  @paginated({ defaultLimit: 100 })
  @tableOperation()
  listChapters(where: FilterBy<ChapterView, ["parentId"]>): ChapterView[] {
    throw new Error("schema declaration only");
  }

  // The trash, the last deleted first: one entry for each delete.
  @rest(HttpMethod.GET, "trash/chapters")
  @paginated({ defaultLimit: 100 })
  @tableOperation({ deleted: true })
  listDeletedChapters(): ChapterView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "chapters/{id}")
  @tableOperation()
  getChapter(id: Identity.UUID): ChapterView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "chapters")
  @tableOperation()
  createChapter(input: CreateChapterInput): ChapterView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "chapters/{id}")
  @tableOperation()
  updateChapter(id: Identity.UUID, input: PlaceChapterInput): ChapterView {
    throw new Error("schema declaration only");
  }

  // Puts a chapter in the trash, with the chapters below it.
  @rest(HttpMethod.DELETE, "chapters/{id}")
  @tableOperation()
  deleteChapter(id: Identity.UUID): ChapterView {
    throw new Error("schema declaration only");
  }

  // Brings a chapter back, with the chapters its delete took along.
  @rest(HttpMethod.POST, "chapters/{id}/restore")
  @tableOperation()
  restoreChapter(id: Identity.UUID, input: PlaceChapterInput): ChapterView {
    throw new Error("schema declaration only");
  }
}

// What Tree and Ordered do with a chapter.
@behaviorOperations(Chapter)
@auth
export abstract class ChapterActions {}

// Deletes a chapter for good once its thirty days in the trash are over.
@behaviorWorker(Chapter)
export abstract class ChapterTimers {}
