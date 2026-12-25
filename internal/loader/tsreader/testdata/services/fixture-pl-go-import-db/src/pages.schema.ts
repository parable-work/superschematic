import { Identity } from "superscalar";
import { AutoGenerate, audience, imports, key, queue, shareLinks, unique } from "@superschematic/db";

// The links pages are opened by.
@shareLinks()
export abstract class ShareLink {}

// A page, by a handle no two pages share, which its lists open to people. Its
// owner is who its writer says, a file's line too.
@audience<Page>({ owner: "owner", levels: ["read", "edit"], links: ShareLink })
export abstract class Page {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  handle: string;
  owner: Identity.UUID;
}

// The imports, how each of their lines went, and the work of settling them.
@imports("runs")
export abstract class ImportRun {}

@imports("lines")
export abstract class ImportLine {}

@queue({ retries: 5, backoff: "1s", lease: "5m" })
@imports("work")
export abstract class ImportWork {}
