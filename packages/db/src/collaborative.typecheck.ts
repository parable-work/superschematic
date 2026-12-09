import type { Collaborative, JsonField } from "./index";

interface DocMeta {
  summary: string;
}

abstract class Note
  implements
    Collaborative<
      Note,
      {
        fields: ["title", "body", "meta", "tags"];
        autoCommit: true;
        maxDocumentBytes: 1048576;
        maxUpdateBytes: 262144;
        maxUpdatesPerMinute: 600;
        compactAfterUpdates: 64;
        shallowAfterCommits: 100;
        history: { enabled: true; maxEntries: 50 };
      }
    >
{
  id!: string;
  title!: string;
  body!: string;
  meta!: JsonField<DocMeta>;
  tags!: string[];
}

// @ts-expect-error unknown field is refused by FieldOf<T>
abstract class BadFieldNote implements Collaborative<BadFieldNote, { fields: ["missing"] }> {
  id!: string;
  title!: string;
}

// @ts-expect-error empty fields tuple is refused
abstract class EmptyFieldsNote implements Collaborative<EmptyFieldsNote, { fields: [] }> {
  id!: string;
  title!: string;
}

export type { Note, BadFieldNote, EmptyFieldsNote };
