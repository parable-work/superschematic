import { Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { HttpMethod, auth, behaviorWorker, moderationOperations, rest, source, tableOperation, userSessions } from "@superschematic/api";
import { Letter, Notice } from "@schemas/fixture-guild-db";

// Signs members in, and lets anyone register.
@userSessions({ register: true })
export class Members {}

// A notice as its readers see it.
@source(Notice)
export abstract class NoticeView {
  id: Identity.UUID;
  body: Nullable<string>;
}

// What a caller sets to post a notice for a member.
@source(Notice)
export abstract class CreateNoticeInput {
  authorId: Identity.UUID;
  body: string;
}

// A letter as its owner sees it.
@source(Letter)
export abstract class LetterView {
  id: Identity.UUID;
  body: Nullable<string>;
}

// What a caller sets to write a letter.
@source(Letter)
export abstract class CreateLetterInput {
  body: string;
}

export class NoticeOperations {
  // Posts a notice for a member.
  @auth
  @rest(HttpMethod.POST, "notices")
  @tableOperation()
  createNotice(_input: CreateNoticeInput): NoticeView {
    throw new Error("schema declaration only");
  }

  // Reads a notice.
  @auth
  @rest(HttpMethod.GET, "notices/{id}")
  @tableOperation()
  getNotice(_id: Identity.UUID): NoticeView {
    throw new Error("schema declaration only");
  }
}

export class LetterOperations {
  // Writes a letter, which the caller owns.
  @auth
  @rest(HttpMethod.POST, "letters")
  @tableOperation()
  createLetter(_input: CreateLetterInput): LetterView {
    throw new Error("schema declaration only");
  }
}

@moderationOperations(Notice)
export abstract class NoticeModeration {}

@moderationOperations(Letter)
export abstract class LetterModeration {}

@behaviorWorker(Notice)
export abstract class NoticeEvents {}

@behaviorWorker(Letter)
export abstract class LetterEvents {}
