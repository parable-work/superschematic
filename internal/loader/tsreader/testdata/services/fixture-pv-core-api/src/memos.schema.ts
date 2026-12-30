import { Generic, Identity } from "superscalar";
import { Nullable, Secret } from "@superschematic/schema";
import { Authenticated, HttpMethod, auth, behaviorOperations, behaviorWorker, rest, source, tableOperation } from "@superschematic/api";
import { Memo } from "@schemas/fixture-pv-core-db";

// A memo as its readers see it.
@source(Memo)
export abstract class MemoView {
  id: Identity.UUID;
  title: string;
  body: Nullable<Generic.JSON>;
  audience: string;
}

// What a caller sets to make a memo, and whom they share it with.
@source(Memo)
export abstract class CreateMemoInput {
  title: string;
  body: Nullable<Generic.JSON>;
  passcode: Nullable<Secret<string>>;
  audience: Nullable<string>;
  audienceNamed: Nullable<Identity.UUID[]>;
  audienceEdit: Nullable<Identity.UUID[]>;
}

// What a caller may change of a memo.
@source(Memo)
export abstract class UpdateMemoInput {
  title: Nullable<string>;
  body: Nullable<Generic.JSON>;
  passcode: Nullable<Secret<string>>;
}

export class Memos extends Authenticated {
  @rest(HttpMethod.GET, "memos/{id}")
  @tableOperation()
  getMemo(id: Identity.UUID): MemoView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "memos")
  @tableOperation()
  createMemo(input: CreateMemoInput): MemoView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "memos/{id}")
  @tableOperation()
  updateMemo(id: Identity.UUID, input: UpdateMemoInput): MemoView {
    throw new Error("schema declaration only");
  }
}

// What Revisions does with a memo.
@behaviorOperations(Memo)
@auth
export abstract class MemoActions {}

// Deletes a memo's old revisions once their thirty days are over.
@behaviorWorker(Memo)
export abstract class MemoTimers {}
