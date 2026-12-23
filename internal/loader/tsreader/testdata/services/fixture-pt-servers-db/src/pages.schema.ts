import { Identity, Temporal } from "superscalar";
import { Nullable, Validate } from "@superschematic/schema";
import { AutoGenerate, Ordered, Relation, Tree, audience, key, tenant, tenantScoped, unique } from "@superschematic/db";

@tenant({ hostField: "host" })
export abstract class Workspace {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  host: string;
}

// A page under another or at the top, whose audience is its parent's unless
// it names its own. A delete takes the pages below it along to the trash.
@audience<Page>({
  inheritFrom: "parent",
  default: "private",
  levels: ["read", "edit"],
  sharePermission: "pages.share"
})
export abstract class Page implements Tree<Page, {
  parent: "parent";
  order: "rank";
  label: "title";
  maxDepth: 8;
  trash: { purgeAfterDays: 30 };
}> {
  @key
  id: AutoGenerate<Identity.UUID>;
  parent: Nullable<Relation<Page, { onDelete: "SET NULL" }>>;
  rank: Ordered<{ within: "parent" }>;
  title: Validate<string, { minLength: 1; maxLength: 80 }>;
  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
  updatedAt: Nullable<Temporal.DateTime>;
  updatedBy: Nullable<Identity.UUID>;
  deletedAt: Nullable<Temporal.DateTime>;
  deletedBy: Nullable<Identity.UUID>;
}

// A tenant's section, under another of the tenant's or at the top.
@tenantScoped()
export abstract class Section implements Tree<Section, {
  parent: "parent";
  order: "rank";
  label: "title";
  trash: { purgeAfterDays: 30 };
}> {
  @key
  id: AutoGenerate<Identity.UUID>;
  parent: Nullable<Relation<Section, { onDelete: "SET NULL" }>>;
  rank: Ordered<{ within: "parent" }>;
  title: Validate<string, { minLength: 1; maxLength: 80 }>;
  createdAt: Temporal.DateTime;
  deletedAt: Nullable<Temporal.DateTime>;
  deletedBy: Nullable<Identity.UUID>;
}
