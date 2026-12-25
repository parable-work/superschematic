import { Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { AutoGenerate, Relation, audience, key, queue, tenant, tenantScoped, unique } from "@superschematic/db";

// A tenant, resolved from the request's host.
@tenant({ hostField: "host" })
export abstract class Workspace {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  host: string;
}

// The queue a folder's change of audience enqueues on.
@queue()
export abstract class AudienceResolving {}

// A folder of pages.
@tenantScoped()
@audience<Folder>({ owner: "owner" })
export abstract class Folder {
  @key
  id: AutoGenerate<Identity.UUID>;

  name: string;

  owner: Identity.UUID;
}

// A page in a folder, whose readers are the folder's.
@tenantScoped()
@audience<Page>({ inheritFrom: "folder", queue: AudienceResolving, owner: "owner" })
export abstract class Page {
  @key
  id: AutoGenerate<Identity.UUID>;

  folder: Nullable<Relation<Folder, { onDelete: "SET NULL" }>>;

  title: string;

  owner: Identity.UUID;
}
