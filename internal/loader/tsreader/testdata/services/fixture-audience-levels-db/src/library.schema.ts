import { Identity, Temporal } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { AutoGenerate, Comments, Relation, Revisions, attachments, audience, key, queue, references } from "@superschematic/db";

// The references a deleted row's cleared, which the build fills.
@queue()
export abstract class ReferenceCleared {}

// The files a row released, which the build fills.
@queue()
export abstract class AttachmentReleased {}

// A folder, in another or in none. A folder in another holds what its
// parent holds, level for level, unless it says otherwise.
@audience<Folder>({
  inheritFrom: "parent",
  default: "private",
  levels: ["read", "comment", "edit"],
  sharePermission: "library.share"
})
export abstract class Folder {
  @key
  id: AutoGenerate<Identity.UUID>;
  parent: Nullable<Relation<Folder, { onDelete: "SET NULL" }>>;
  name: string;
  createdBy: Identity.UUID;
}

// A document, in a folder or in none, which holds a conversation and the
// history of its changes. A reader reads all three; a commenter also
// comments and proposes a change; an editor also changes the document. A
// message is pinned by an editor, which its declaration leaves to a
// commenter. Its references and its files are the document's own: a reader
// reads them, and an editor changes them.
@audience<Document>({
  inheritFrom: "folder",
  levels: ["read", "comment", "edit"],
  sharePermission: "library.share",
  operationLevels: { "Comments.pin": "edit" }
})
@references<Document>({ cleared: ReferenceCleared })
@attachments<Document>({ released: AttachmentReleased })
export abstract class Document
  implements Comments<Document, { resolvePermission: "library.resolve" }>, Revisions<Document, { review: { permission: "library.review" } }>
{
  @key
  id: AutoGenerate<Identity.UUID>;
  folder: Nullable<Relation<Folder, { onDelete: "SET NULL" }>>;
  title: string;
  body: Nullable<string>;
  createdBy: Identity.UUID;
  updatedAt: Temporal.DateTime;
}

// A sheet, which is read or edited and nothing between: a comment on it
// needs edit. It names its owner in a field a write may set, and only its
// owner shares it.
@audience<Sheet>({ owner: "owner", default: "private", levels: ["read", "edit"] })
export abstract class Sheet implements Comments<Sheet, {}> {
  @key
  id: AutoGenerate<Identity.UUID>;
  owner: Identity.UUID;
  title: string;
}
