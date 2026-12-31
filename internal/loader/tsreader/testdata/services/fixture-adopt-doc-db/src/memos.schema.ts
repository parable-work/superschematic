import { Identity, Text } from "superscalar";
import { AutoGenerate, Collaborative, RichText, block, key } from "@superschematic/db";

// A block of the project's own, which Markdown writes as a tag.
@block({ content: "none" })
export abstract class Badge {
  label: string;
}

export abstract class Memo {
  @key id: AutoGenerate<Identity.UUID>;
  title: string;
  notes?: Text.Markdown;
  body?: RichText<{ blocks: [Badge] }>;
}

// A memo whose editors hold a draft of its text and of its document (#697),
// and commit it themselves.
export abstract class SharedMemo
  implements Collaborative<SharedMemo, { fields: ["notes", "body"]; autoCommit: false }>
{
  @key id: AutoGenerate<Identity.UUID>;
  title: string;
  notes?: Text.Markdown;
  body?: RichText<{ blocks: [Badge] }>;
}
