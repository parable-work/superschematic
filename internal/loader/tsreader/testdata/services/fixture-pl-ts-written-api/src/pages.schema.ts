import { Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { Authenticated, HttpMethod, auth, behaviorOperations, rest, shareLinkOperations, source, tableOperation, worker } from "@superschematic/api";
import { envVars, providers } from "@superschematic/schema-config";
import { NoticeWork, Page, PageMentions } from "@schemas/fixture-pl-ts-written-db";

// The notifier's channel.
@envVars
@providers({ CHANNEL: "channel" })
export abstract class WrittenConfig {
  CHANNEL: Nullable<string>;
}

@source(Page)
export abstract class PageView {
  id: Identity.UUID;
  title: string;
}

@source(Page)
export abstract class CreatePageInput {
  title: string;
  audience: Nullable<string>;
  audienceNamed: Nullable<Identity.UUID[]>;
}

export class Pages extends Authenticated {
  @rest(HttpMethod.GET, "pages/{id}")
  @tableOperation()
  getPage(id: Identity.UUID): PageView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "pages")
  @tableOperation()
  createPage(input: CreatePageInput): PageView {
    throw new Error("schema declaration only");
  }
}

// The page's draft, of which a link alone reads what its page shows.
@behaviorOperations(Page)
@auth
export abstract class PageActions {}

@shareLinkOperations(Page)
@auth
export abstract class PageLinks {}

// Whom a page mentions, and the notices of it, which the generated workers
// hand the notifier.
@worker({ queue: PageMentions })
export abstract class TellMentioned {}

@worker({ queue: NoticeWork })
export abstract class SendNotices {}
