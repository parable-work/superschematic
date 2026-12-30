import { Generic, Identity, Temporal } from "superscalar";
import { Nullable, Secret, Validate } from "@superschematic/schema";
import { AutoGenerate, Revisions, audience, key } from "@superschematic/db";

// A memo whose history a person can use (#1360): changes that follow each
// other make one revision, one without a name goes after thirty days, and a
// caller may propose a change. Its audience is no part of a revision, and its
// passcode is in one, which no answer shows.
@audience<Memo>({
  default: "private",
  levels: ["read", "comment", "edit"],
  sharePermission: "memos.share"
})
export abstract class Memo implements Revisions<Memo, {
  fold: { quietMinutes: 5 };
  keep: { days: 30 };
  review: { permission: "memos.review" };
}> {
  @key
  id: AutoGenerate<Identity.UUID>;
  title: Validate<string, { minLength: 1; maxLength: 80 }>;
  body: Nullable<Generic.JSON>;
  passcode: Nullable<Secret<string>>;
  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
  updatedAt: Nullable<Temporal.DateTime>;
  updatedBy: Nullable<Identity.UUID>;
}
