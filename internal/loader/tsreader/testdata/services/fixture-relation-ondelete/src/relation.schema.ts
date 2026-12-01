import { Identity } from "superscalar";
import { Default, Nullable } from "@superschematic/schema";
import { AutoGenerate, Relation, key } from "@superschematic/db";

// Referenced parent table.
export abstract class Parent {
  @key
  id: AutoGenerate<Identity.UUID>;
}

// Child with relation forms covering every onDelete action: bare (default
// CASCADE), RESTRICT, NO ACTION, nullable SET NULL, required SET DEFAULT with
// a Default, and nullable SET DEFAULT.
export abstract class Child {
  @key
  id: AutoGenerate<Identity.UUID>;
  parentBare: Relation<Parent>;
  parentRestrict: Relation<Parent, { onDelete: "RESTRICT" }>;
  parentNoAction: Relation<Parent, { onDelete: "NO ACTION" }>;
  parentSetNull: Nullable<Relation<Parent, { onDelete: "SET NULL" }>>;
  parentSetDefault: Default<
    Relation<Parent, { onDelete: "SET DEFAULT" }>,
    "00000000-0000-4000-8000-000000000001"
  >;
  parentSetDefaultNullable: Nullable<Relation<Parent, { onDelete: "SET DEFAULT" }>>;
}
