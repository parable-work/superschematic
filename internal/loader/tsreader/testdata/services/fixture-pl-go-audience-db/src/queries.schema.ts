import { Identity } from "superscalar";
import { query } from "@superschematic/db";

export abstract class FolderQuery {
  // What the names begin with.
  prefix: string;
}

export abstract class FolderRow {
  id: Identity.UUID;
  name: string;
}

// The folders the caller sees.
@query<FolderQuery, FolderRow>({
  sql: `SELECT f.id, f.name FROM folder f WHERE :audience(f) AND f.name LIKE :prefix || '%' ORDER BY f.name`,
})
export abstract class VisibleFolders {}

// The folders whose parent the caller sees too.
@query<FolderQuery, FolderRow>({
  sql: `SELECT f.id, f.name FROM folder f JOIN folder p ON p.id = f.parent_id AND :audience(p) WHERE :audience(f) AND f.name LIKE :prefix || '%' ORDER BY f.name`,
})
export abstract class NestedFolders {}

// A query that marks no audience, which a link alone may not run.
@query<FolderQuery, FolderRow>({
  sql: `SELECT m.id, m.name FROM memo m WHERE m.name LIKE :prefix || '%' ORDER BY m.name`,
})
export abstract class Memos {}
