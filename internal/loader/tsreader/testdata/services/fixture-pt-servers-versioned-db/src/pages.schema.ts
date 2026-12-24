import { Identity, Temporal } from "superscalar";
import { Nullable, Validate } from "@superschematic/schema";
import { AutoGenerate, Ordered, Relation, Tree, key, versioned } from "@superschematic/db";

// A chapter under another or at the top, each write of which is kept.
@versioned
export abstract class Chapter implements Tree<Chapter, {
  parent: "parent";
  order: "rank";
  label: "title";
  trash: { purgeAfterDays: 30 };
}> {
  @key
  id: AutoGenerate<Identity.UUID>;
  parent: Nullable<Relation<Chapter, { onDelete: "SET NULL" }>>;
  rank: Ordered<{ within: "parent" }>;
  title: Validate<string, { minLength: 1; maxLength: 80 }>;
  createdAt: Temporal.DateTime;
  updatedAt: Nullable<Temporal.DateTime>;
  updatedBy: Nullable<Identity.UUID>;
  deletedAt: Nullable<Temporal.DateTime>;
  deletedBy: Nullable<Identity.UUID>;
}
