import { Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { AutoGenerate, Relation, audience, key, projection, queue, references, searchable, shareLinks } from "@superschematic/db";

// The links folders are opened by.
@shareLinks()
export abstract class ShareLink {}

// One message per folder whose words changed.
@queue()
export abstract class SearchIndexing {}

// A folder, in another or at the top.
@audience<Folder>({
  owner: "owner",
  inheritFrom: "parent",
  levels: ["read", "comment", "edit"],
  public: true,
  links: ShareLink
})
@references<Folder>()
@searchable<Folder>({ title: "name", queue: SearchIndexing })
export abstract class Folder {
  @key
  id: AutoGenerate<Identity.UUID>;

  name: string;

  owner: Identity.UUID;

  parent: Nullable<Relation<Folder, { onDelete: "SET NULL" }>>;
}

// The folders as a list shows them, whose rows keep to the folder's
// audience.
@projection<Folder>({ name: "folder_list", migration: "20261224000000" })
export abstract class FolderListEntry {
  id: Identity.UUID;
  name: string;
}

// What has no audience: every row is everyone's but a link's.
@references<Memo>({ tables: [Folder], maxPerRow: 1000 })
@searchable<Memo>({ title: "name", queue: SearchIndexing })
export abstract class Memo {
  @key
  id: AutoGenerate<Identity.UUID>;

  name: string;
}
