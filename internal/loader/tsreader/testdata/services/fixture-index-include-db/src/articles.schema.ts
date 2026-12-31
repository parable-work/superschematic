import { Identity, Temporal } from "superscalar";
import { Nullable, Validate } from "@superschematic/schema";
import { AutoGenerate, index, key } from "@superschematic/db";

// Indexes that keep values beside their keys, and an expression with an
// operator class of its own, which PostgreSQL alone has.

// What state an article is in.
export enum ArticleState {
  Draft = "draft",
  Published = "published"
}

// An article. A list of an author's reads each title and state from the
// index alone, its slug is unique, and a search by the start of a title
// takes the operator class for patterns.
@index<Article>(["author", "-editedAt"], { name: "author_list", include: ["title", "state"] })
@index<Article>(["slug"], { unique: true, include: ["title"] })
@index<Article>(["author", { fields: ["title"], expression: "lower(title)", ops: "text_pattern_ops", desc: true }], { name: "author_title" })
export abstract class Article {
  @key
  id: AutoGenerate<Identity.UUID>;
  author: Identity.UUID;
  slug: Validate<string, { maxLength: 60 }>;
  title: Validate<string, { maxLength: 200 }>;
  state: ArticleState;
  body: string;
  editedAt: Nullable<Temporal.DateTime>;
}
