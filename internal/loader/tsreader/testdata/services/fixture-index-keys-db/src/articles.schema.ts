import { Identity, Temporal } from "superscalar";
import { Default, Nullable, Validate } from "@superschematic/schema";
import { AutoGenerate, Mergeable, Relation, index, key } from "@superschematic/db";

// Indexes whose keys say more than a field's name, on both dialects: a key
// in descending order, an expression beside other keys, two expressions
// over one field, an expression that reads no field, and a unique index
// that holds deleted rows too.

// A space of articles. Two that turn out to be one are merged.
export abstract class Space implements Mergeable {
  @key
  id: AutoGenerate<Identity.UUID>;
  name: string;
}

// An article of a space. Its title is unique in the space without regard to
// case, among the articles that are not deleted. A space's list begins with
// the article edited last and ends with those never edited.
@index<Article>(["space", { fields: ["title"], expression: "lower(title)" }], { unique: true, name: "space_title" })
@index<Article>(["space", "-editedAt", "-id"])
export abstract class Article {
  @key
  id: AutoGenerate<Identity.UUID>;
  space: Relation<Space>;
  title: Validate<string, { minLength: 1; maxLength: 200 }>;
  views: Default<number, 0>;
  editedAt: Nullable<Temporal.DateTime>;
  deletedAt: Nullable<Temporal.DateTime>;
  deletedBy: Nullable<Identity.UUID>;
}

// A request to import a file into a space, which a caller may send again. Its
// token is used once in a space, also after the request was deleted.
@index<ImportRequest>(["space", "token"], { unique: true, includeDeleted: true })
export abstract class ImportRequest {
  @key
  id: AutoGenerate<Identity.UUID>;
  space: Relation<Space>;
  token: string;
  note: Nullable<string>;
  deletedAt: Nullable<Temporal.DateTime>;
  deletedBy: Nullable<Identity.UUID>;
}

// A run of a space's imports. A space has one open at a time.
@index<ImportRun>(["space", { fields: [], expression: "TRUE" }], { unique: true, name: "one_open", where: "open" })
export abstract class ImportRun {
  @key
  id: AutoGenerate<Identity.UUID>;
  space: Relation<Space>;
  open: boolean;
  step: Default<string, "start">;
}

// A word people search by: once per kind without regard to case, and listed
// with the longest first.
@index<Keyword>(
  [
    { fields: ["word"], expression: "lower(word)" },
    { fields: ["kind", "word"], expression: "kind || ':' || CAST(length(word) AS text)" }
  ],
  { unique: true, name: "word_kind" }
)
@index<Keyword>(["kind", { fields: ["word"], expression: "length(word)", desc: true }])
export abstract class Keyword {
  @key
  id: AutoGenerate<Identity.UUID>;
  word: string;
  kind: string;
  weight: Default<number, 1>;
}
