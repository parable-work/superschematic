import { Identity, Temporal } from "superscalar";
import { Nullable, Validate } from "@superschematic/schema";
import { Authenticated, HttpMethod, SortBy, paginated, requirePermission, rest, source, tableOperation } from "@superschematic/api";
import { Folder, Label, Memo, Slip } from "@schemas/fixture-pt-routes-db";

// A folder as its readers see it, in the tree and in the trash.
@source(Folder)
export abstract class FolderView {
  id: Identity.UUID;
  parentId: Nullable<Identity.UUID>;
  name: string;
  createdAt: Temporal.DateTime;
  deletedAt: Nullable<Temporal.DateTime>;
  deletedBy: Nullable<Identity.UUID>;
}

// What a caller sets to make a folder, and whom it shares it with.
@source(Folder)
export abstract class CreateFolderInput {
  parentId: Nullable<Identity.UUID>;
  name: Validate<string, { minLength: 1; maxLength: 40 }>;
  audience: Nullable<string>;
  audienceEveryone: Nullable<string>;
  audienceNamed: Nullable<Identity.UUID[]>;
  audienceEdit: Nullable<Identity.UUID[]>;
}

// What a caller may set of a folder it restores: where it goes, and a name
// no live folder has.
@source(Folder)
export abstract class PlaceFolderInput {
  parentId: Nullable<Identity.UUID>;
  name: Nullable<Validate<string, { minLength: 1; maxLength: 40 }>>;
}

// A memo as its owner sees it.
@source(Memo)
export abstract class MemoView {
  id: Identity.UUID;
  owner: Identity.UUID;
  text: string;
  deletedAt: Nullable<Temporal.DateTime>;
}

// What a caller sets to write a memo of its own.
@source(Memo)
export abstract class CreateMemoInput {
  text: Validate<string, { minLength: 1 }>;
}

// A slip.
@source(Slip)
export abstract class SlipView {
  id: Identity.UUID;
  title: string;
}

// A label, whose delete keeps nothing.
@source(Label)
export abstract class LabelView {
  id: Identity.UUID;
  name: string;
}

export class Folders extends Authenticated {
  // The live folders the caller may read.
  @rest(HttpMethod.GET, "folders")
  @paginated({ defaultLimit: 50 })
  @tableOperation()
  listFolders(): FolderView[] {
    throw new Error("schema declaration only");
  }

  // The deleted folders the caller may read, the last deleted first, and
  // every one of them as a stream.
  @rest(HttpMethod.GET, "trash/folders")
  @paginated({ defaultLimit: 2, maxLimit: 3 })
  @tableOperation({ deleted: true, export: true })
  listDeletedFolders(): FolderView[] {
    throw new Error("schema declaration only");
  }

  // The deleted folders of the one the path names, by name unless the
  // request asks otherwise.
  @rest(HttpMethod.GET, "folders/{parentId}/trash")
  @paginated({ defaultSort: "name" })
  @tableOperation({ deleted: true })
  listDeletedChildren(parentId: Identity.UUID, sort: SortBy<FolderView, ["name", "createdAt"]>): FolderView[] {
    throw new Error("schema declaration only");
  }

  // One live folder.
  @rest(HttpMethod.GET, "folders/{id}")
  @tableOperation()
  getFolder(id: Identity.UUID): FolderView {
    throw new Error("schema declaration only");
  }

  // A new folder.
  @rest(HttpMethod.POST, "folders")
  @tableOperation()
  createFolder(input: CreateFolderInput): FolderView {
    throw new Error("schema declaration only");
  }

  // Changes a folder's place or name.
  @rest(HttpMethod.PATCH, "folders/{id}")
  @tableOperation()
  updateFolder(id: Identity.UUID, input: PlaceFolderInput): FolderView {
    throw new Error("schema declaration only");
  }

  // Deletes a folder, which is kept.
  @rest(HttpMethod.DELETE, "folders/{id}")
  @requirePermission(["folders.write"])
  @tableOperation()
  deleteFolder(id: Identity.UUID): FolderView {
    throw new Error("schema declaration only");
  }

  // Restores a deleted folder as it was, or up to four of them.
  @rest(HttpMethod.POST, "folders/{id}/restore")
  @requirePermission(["folders.write"])
  @tableOperation({ batch: { max: 4 } })
  restoreFolder(id: Identity.UUID): FolderView {
    throw new Error("schema declaration only");
  }

  // Restores a deleted folder into another place, or under another name.
  @rest(HttpMethod.POST, "folders/{id}/place/restore")
  @requirePermission(["folders.write"])
  @tableOperation()
  placeFolder(id: Identity.UUID, input: PlaceFolderInput): FolderView {
    throw new Error("schema declaration only");
  }

  // Restores a deleted folder of the one the path names.
  @rest(HttpMethod.POST, "folders/{parentId}/children/{id}/restore")
  @requirePermission(["folders.write"])
  @tableOperation()
  restoreChild(parentId: Identity.UUID, id: Identity.UUID): FolderView {
    throw new Error("schema declaration only");
  }
}

export class Memos extends Authenticated {
  // A new memo of the caller's.
  @rest(HttpMethod.POST, "memos")
  @tableOperation({ by: ["owner"] })
  createMemo(input: CreateMemoInput): MemoView {
    throw new Error("schema declaration only");
  }

  // Deletes a memo of the caller's.
  @rest(HttpMethod.DELETE, "memos/{id}")
  @tableOperation({ by: ["owner"] })
  deleteMemo(id: Identity.UUID): MemoView {
    throw new Error("schema declaration only");
  }

  // The caller's deleted memos, and everyone's for a memos.admin.
  @rest(HttpMethod.GET, "trash/memos")
  @paginated()
  @tableOperation({ by: ["owner"], overridePermission: "memos.admin", deleted: true })
  listDeletedMemos(): MemoView[] {
    throw new Error("schema declaration only");
  }

  // Restores a deleted memo of the caller's.
  @rest(HttpMethod.POST, "memos/{id}/restore")
  @tableOperation({ by: ["owner"], overridePermission: "memos.admin" })
  restoreMemo(id: Identity.UUID): MemoView {
    throw new Error("schema declaration only");
  }
}

export class Slips extends Authenticated {
  // The deleted slips, of a table that composes a behavior.
  @rest(HttpMethod.GET, "trash/slips")
  @paginated()
  @tableOperation({ deleted: true })
  listDeletedSlips(): SlipView[] {
    throw new Error("schema declaration only");
  }

  // Restores a deleted slip, through the behaviors' core.
  @rest(HttpMethod.POST, "slips/{id}/restore")
  @tableOperation()
  restoreSlip(id: Identity.UUID): SlipView {
    throw new Error("schema declaration only");
  }
}

export class Labels extends Authenticated {
  // The labels.
  @rest(HttpMethod.GET, "labels")
  @paginated()
  @tableOperation()
  listLabels(): LabelView[] {
    throw new Error("schema declaration only");
  }
}
